package imap

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/cenkalti/backoff/v7"
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gmailapi "go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/namematch"
	"golang.org/x/time/rate"
)

// Option is a functional option for Client.
type Option func(*Client)

// WithListPageSize sets how many message IDs to return between checkpoints.
func WithListPageSize(size int) Option {
	return func(c *Client) {
		if size > 0 {
			c.listPageSize = size
		}
	}
}

// WithLogger sets the logger.
func WithLogger(logger *slog.Logger) Option {
	return func(c *Client) { c.logger = logger }
}

// WithTrustedSentMailboxes names this source's Sent-folder mailboxes the
// user explicitly configured, for servers whose (possibly localized) Sent
// folder advertises no RFC 6154 \Sent role. This is an opt-in trust
// assumption for servers without role discovery, not provider evidence: it
// extends snapshot-refresh authorization to these mailboxes exactly like an
// unambiguous advertised \Sent role. The configuration is derived from the
// per-source sync configuration by the caller and is never cleared by
// connection rediscovery.
func WithTrustedSentMailboxes(names []string) Option {
	return func(c *Client) {
		if len(names) == 0 {
			return
		}
		trusted := make(map[string]bool, len(names))
		for _, name := range names {
			if name = strings.TrimSpace(name); name != "" {
				trusted[name] = true
			}
		}
		c.trustedOutgoingMailboxes = trusted
		c.configuredSentMailboxes = trusted
	}
}

// WithTokenSource sets a callback that provides OAuth2 access tokens
// for XOAUTH2 SASL authentication. Required when Config.AuthMethod is AuthXOAuth2.
func WithTokenSource(fn func(ctx context.Context) (string, error)) Option {
	return func(c *Client) { c.tokenSource = fn }
}

// WithDateFilter restricts IMAP SEARCH to messages within the given date range.
func WithDateFilter(since, before time.Time) Option {
	return func(c *Client) {
		c.since = since
		c.before = before
	}
}

// WithListProgress sets a callback reporting mailbox-enumeration
// progress during the first ListMessages call of a session. See the
// listProgress field for the callback contract.
func WithListProgress(fn func(done, total int, mailbox string, found, unchanged int)) Option {
	return func(c *Client) { c.listProgress = fn }
}

// WithFolderFilter sets folder include/exclude lists for a single sync run.
// --folder/--skip-folder replaces or filters the config's folder list.
func WithFolderFilter(include, exclude []string) Option {
	return func(c *Client) {
		c.folderFilterInclude = include
		c.folderFilterExclude = exclude
		c.savedFolderExclusions = false
	}
}

// WithSavedFolderExclusions excludes the account's saved imap_skip_folders.
// Unlike a --skip-folder override, saved exclusions that skip only Trash or
// Junk still let the sync reconcile deletions in the folders it scans.
func WithSavedFolderExclusions(exclude []string) Option {
	return func(c *Client) {
		c.folderFilterInclude = nil
		c.folderFilterExclude = exclude
		c.savedFolderExclusions = true
	}
}

// fetchChunkSize is the maximum number of UIDs per UID FETCH command.
// Large FETCH sets cause server-side timeouts on big mailboxes; chunking
// keeps each round-trip short.
//
// listPageSize is the number of message IDs returned per ListMessages
// call. Each page ends with a checkpoint write and a progress update,
// and IMAP fetches are slow enough (single connection, chunked FETCH)
// that Gmail-sized 500-message pages left half-minute gaps between
// progress updates.
const (
	fetchChunkSize = 50
	listPageSize   = 100
)

// Trash is the canonical fallback name for the trash mailbox on servers
// that do not advertise \Trash via special-use attributes.
const Trash = "Trash"

// Client implements gmail.API for IMAP servers.
type Client struct {
	config      *Config
	password    string
	tokenSource func(ctx context.Context) (string, error) // XOAUTH2 token callback
	logger      *slog.Logger

	mu                          sync.Mutex
	conn                        *imapclient.Client
	selectedMailbox             string            // currently selected mailbox
	selectedUIDValidity         uint32            // UIDVALIDITY from the last SELECT
	expectedUIDValidity         map[string]uint32 // per mailbox, required before removing messages
	selectedNumMessages         uint32            // EXISTS count from the last SELECT
	mailboxCache                []string          // cached list of selectable mailboxes
	listPageSize                int
	messageListCache            []gmailapi.MessageID // full message ID list, built once per session
	trashMailboxes              map[string]bool      // LIST-advertised \Trash mailboxes, or fallback Trash names
	trashMailbox                string               // cached primary trash mailbox name
	junkMailboxes               map[string]bool      // LIST-advertised \Junk mailboxes, or fallback Junk names
	junkMailbox                 string               // cached primary junk/spam mailbox name
	allMailFolder               string               // mailbox with \All attribute (empty if not detected)
	advertisedOutgoingMailboxes map[string]bool      // unambiguous LIST-advertised \Sent or \Drafts placement
	advertisedSentMailboxes     map[string]bool      // unambiguous LIST-advertised \Sent placement
	advertisedDraftsMailboxes   map[string]bool      // unambiguous LIST-advertised \Drafts placement
	conflictingRoleMailboxes    map[string]bool      // LIST-advertised \All/\Junk/\Trash roles, or INBOX
	trustedOutgoingMailboxes    map[string]bool      // explicit user-configured outgoing mailboxes
	configuredSentMailboxes     map[string]bool      // explicit per-source Sent-folder configuration (never cleared)
	msgIDToLabels               map[string][]string  // RFC822 Message-ID → mailbox memberships
	seenRFC822IDs               map[string]firstCopy // dedup overlapping mailbox copies
	seenTrustedRFC822IDs        map[string]bool      // identities already carried by a trusted full raw this run
	preferredRawSourceIDs       map[[32]byte]string  // raw digest → canonical \All source ID
	sourceMessageAliases        map[string]string    // mailbox UID source ID → durable canonical source ID
	activeSourceAliases         map[string]string    // aliases validated by this session's QRESYNC SELECTs
	labelMapComplete            bool                 // latest listing collected every mailbox membership
	since                       time.Time            // IMAP SINCE date filter (zero = no filter)
	before                      time.Time            // IMAP BEFORE date filter (zero = no filter)

	repeatedIDs map[string]map[string]bool // Message-ID to folders containing multiple UIDs

	mailboxAttrs map[string][]imap.MailboxAttr // LIST attributes by selectable mailbox

	relocationCandidateLoader func(context.Context, []string) ([]RelocationCandidate, error)
	relocationTargets         map[string]gmailapi.MessageRelocationTarget

	// aliasLoader resolves durable aliases for the mailbox UIDs a listing
	// actually touches. Nil when the caller keeps no durable state.
	aliasLoader     func(mailbox string, uids []uint32) (map[string]string, error)
	aliasLoadWarned bool // one failing load must not warn once per request

	// storedMembershipLoader reads archived flags so a listing on a server
	// without mod-sequences can refresh flags of messages it already holds.
	// Nil disables the refresh.
	storedMembershipLoader func(ctx context.Context, mailbox string, uidValidity uint32, uids []uint32) (map[uint32]StoredMembership, error)

	// folderFilter overrides which mailboxes are included in the sync.
	// Zero-valued (empty include and exclude) means "all mailboxes".
	folderFilterInclude, folderFilterExclude []string

	// savedFolderExclusions marks folderFilterExclude as the account's saved
	// imap_skip_folders list rather than a one-run --skip-folder override.
	savedFolderExclusions bool

	forceFullEnumeration  bool
	priorFolderStates     map[string]FolderState // saved states from the last completed sync
	observedFolderStates  map[string]FolderState // states captured during this session's listing
	folderStateSave       func(string, FolderState)
	pendingFolderStates   map[string]FolderState
	pendingFolderCounts   map[string]int
	pendingMessageFolder  map[string]string
	completedFolders      map[string]bool
	observedMailboxDeltas []MailboxDelta
	observedMemberships   []MembershipObservation
	copyOf                map[string]string // source ID of a skipped copy → source ID of the first one with its bytes
	archivedCopies        map[string]int64  // source ID of a copy → internal ID of the archived message it matches
	qresyncEnabled        bool
	qresyncCaptureMu      sync.Mutex
	qresyncCapture        *protocolDeltaCapture

	// listProgress, when set, is invoked during message-list
	// enumeration: once with done=0 after the mailbox list is known,
	// then after each mailbox is checked (the final call has
	// done == total). found is the running message-ID count and
	// unchanged the running count of mailboxes skipped via saved
	// folder state.
	listProgress                func(done, total int, mailbox string, found, unchanged int)
	connectRetryInitialInterval time.Duration
	connectRetryNotify          backoff.Notify
	commandLimiter              *rate.Limiter
	received                    atomic.Int64
	commandNow                  func() time.Time
	commandSleep                func(context.Context, time.Duration) error
	tlsConfig                   *tls.Config
	watchHint                   func()
	idleDoneTimeout             time.Duration
	idleRenewInterval           time.Duration
}

// NewClient creates a new IMAP client.
func NewClient(cfg *Config, password string, opts ...Option) *Client {
	c := &Client{
		config:                      cfg,
		password:                    password,
		logger:                      slog.Default(),
		labelMapComplete:            true,
		connectRetryInitialInterval: 5 * time.Second,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// LabelsSnapshotComplete reports whether a sync sees every mailbox label.
// Folder- and date-filtered syncs only have a partial label view and must not
// replace labels or canonical message IDs discovered by an earlier full sync.
//
// A listing that skipped mailboxes it proved unchanged also holds a partial
// in-session label map, but it stays complete here: those mailboxes' deltas and
// memberships are published intact, and the post-sync mailbox-delta transaction
// is what reconciles labels. Syncer guarantees the pairing by forcing full
// enumeration on any client that reconciles labels immediately instead.
func (c *Client) LabelsSnapshotComplete() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.labelMapComplete &&
		c.config != nil &&
		!c.labelsSnapshotFilteredLocked()
}

func (c *Client) labelsSnapshotFilteredLocked() bool {
	return c.config != nil &&
		(!c.since.IsZero() ||
			!c.before.IsZero() ||
			len(c.config.Folders) > 0 ||
			len(c.folderFilterInclude) > 0 ||
			len(c.folderFilterExclude) > 0)
}

// transportProbe records the first zero-byte transport error seen on the
// connection. The pinned IMAP client reports a clean close before the
// greeting as a plain "connection closed" error without the socket cause, so
// the retry decision reads the cause from here instead.
type transportProbe struct {
	net.Conn

	// received is when the server last sent anything, for commandSilence.
	received *atomic.Int64

	mu  sync.Mutex
	err error
}

func (c *transportProbe) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.received != nil {
		c.received.Store(time.Now().UnixNano())
	}
	c.record(n, err)
	return n, err //nolint:wrapcheck // net.Conn errors retain their typed transport cause
}

func (c *transportProbe) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.record(n, err)
	return n, err //nolint:wrapcheck // net.Conn errors retain their typed transport cause
}

func (c *transportProbe) record(n int, err error) {
	if n > 0 || err == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
	}
}

func (c *transportProbe) transportError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// isProtocolFailure reports whether the server answered and refused: an IMAP
// status response, a TLS alert, or a certificate the client rejected. These
// never get a retry, whatever the socket did afterwards.
func isProtocolFailure(err error) bool {
	if _, ok := errors.AsType[*imap.Error](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	return false
}

// retryableConnect decides whether a failed connection attempt gets a retry.
// The returned error usually carries the transport cause; the probe covers
// the case where the IMAP client dropped it.
func retryableConnect(err error, probe *transportProbe) bool {
	if isProtocolFailure(err) {
		return false
	}
	if isRetryableTransportError(err) {
		return true
	}
	return probe != nil && isRetryableTransportError(probe.transportError())
}

func isRetryableTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, ok := errors.AsType[*retryableConnectError](err); ok {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) { //nolint:staticcheck // legacy net.Error implementations can mark transient transport failures.
		return true
	}
	return slices.ContainsFunc(transportErrnos, func(errno syscall.Errno) bool {
		return errors.Is(err, errno)
	})
}

// A greeting failure can hide the socket EOF in the IMAP library's error.
// Preserve the transport probe's classification across retry exhaustion without
// changing the error text or discarding its underlying cause.
type retryableConnectError struct{ err error }

func (e *retryableConnectError) Error() string { return e.err.Error() }
func (e *retryableConnectError) Unwrap() error { return e.err }

// connect establishes and authenticates the IMAP connection. Caller must hold mu.
func (c *Client) connect(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}

	conn, err := c.connectTransport(ctx)
	if err != nil {
		return err
	}

	switch c.config.EffectiveAuthMethod() {
	case AuthXOAuth2:
		if c.tokenSource == nil {
			_ = conn.Close()
			return errors.New("XOAUTH2 auth requires a token source (use WithTokenSource)")
		}
		var token string
		if err := waitAuthenticationContext(ctx, conn, func() error {
			var err error
			token, err = c.tokenSource(ctx)
			return err
		}); err != nil {
			_ = conn.Close()
			return fmt.Errorf("get XOAUTH2 token: %w", err)
		}
		saslClient := NewXOAuth2Client(c.config.Username, token)
		if err := waitAuthenticationContext(ctx, conn, func() error {
			if err := c.waitCommand(ctx); err != nil {
				return err
			}
			return conn.Authenticate(saslClient)
		}); err != nil {
			_ = conn.Close()
			return fmt.Errorf("XOAUTH2 authenticate: %w", err)
		}
	default:
		if err := waitAuthenticationContext(ctx, conn, func() error {
			if err := c.waitCommand(ctx); err != nil {
				return err
			}
			return conn.Login(c.config.Username, c.password).Wait()
		}); err != nil {
			_ = conn.Close()
			return fmt.Errorf("IMAP login: %w", err)
		}
	}

	// go-imap sends UTF-8 mailbox names when IMAP4rev2 is advertised. A
	// server advertising both revisions still uses rev1 mailbox syntax until
	// ENABLE IMAP4rev2 (RFC 9051 section 6.1.1), so negotiate it before any
	// mailbox command. Otherwise LIST succeeds but STATUS/SELECT of non-ASCII
	// names can fail, preventing a complete incremental baseline.
	if caps := conn.Caps(); caps.Has(imap.CapIMAP4rev1) && caps.Has(imap.CapIMAP4rev2) {
		if err := waitAuthenticationContext(ctx, conn, func() error {
			if err := c.waitCommand(ctx); err != nil {
				return err
			}
			data, err := conn.Enable(imap.CapIMAP4rev2).Wait()
			if err != nil {
				return fmt.Errorf("ENABLE IMAP4rev2: %w", err)
			}
			if data == nil || !data.Caps.Has(imap.CapIMAP4rev2) {
				return errors.New("server did not enable IMAP4rev2")
			}
			return nil
		}); err != nil {
			_ = conn.Close()
			return fmt.Errorf("enable IMAP4rev2 mailbox encoding: %w", err)
		}
	}

	c.conn = conn
	c.selectedMailbox = ""
	c.selectedUIDValidity = 0
	c.qresyncEnabled = false
	c.logger.Debug("connected and authenticated", "user", c.config.Username)
	return nil
}

func (c *Client) connectTransport(ctx context.Context) (*imapclient.Client, error) {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = c.connectRetryInitialInterval
	policy.MaxInterval = 45 * time.Second
	policy.Multiplier = 3
	attempt := 0
	conn, err := backoff.Retry(ctx, func() (*imapclient.Client, error) {
		attempt++
		conn, retry, err := c.connectTransportOnce(ctx)
		if err != nil && (!retry || ctx.Err() != nil) {
			return conn, backoff.Permanent(err)
		}
		if err != nil && retry {
			err = &retryableConnectError{err: err}
		}
		return conn, err
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(4), backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(err error, delay time.Duration) {
			c.logger.Warn("retrying IMAP connection",
				"addr", c.config.Addr(),
				"attempt", attempt+1,
				"limit", 4,
				"delay", delay,
				"error", err,
			)
			if c.connectRetryNotify != nil {
				c.connectRetryNotify(err, delay)
			}
		}))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) || errors.Is(retryErr.Cause, backoff.ErrExhausted) {
			return nil, retryErr.LastErr
		}
		return nil, ctx.Err()
	}
	return conn, nil
}

func (c *Client) connectTransportOnce(ctx context.Context) (*imapclient.Client, bool, error) {
	addr := c.config.Addr()
	c.logger.Debug("connecting to IMAP server", "addr", addr, "tls", c.config.TLS, "starttls", c.config.STARTTLS)

	handler := &imapclient.UnilateralDataHandler{Vanished: c.captureQresyncVanished}
	if c.watchHint != nil {
		// Capture the callback, not the mutable client field: decoder handlers
		// run until the dedicated transport has been closed and joined.
		hint := c.watchHint
		handler.Mailbox = func(*imapclient.UnilateralDataMailbox) { hint() }
		handler.Expunge = func(uint32) { hint() }
		handler.Fetch = func(msg *imapclient.FetchMessageData) {
			hint()
			// The IMAP decoder hands FETCH to this callback. Consume without
			// retaining literals so it can keep decoding IDLE updates/DONE.
			for {
				// Next drains any unread literal before advancing to the next item.
				if item := msg.Next(); item == nil {
					break
				}
			}
		}
		handler.Vanished = func(uids imap.UIDSet, earlier bool) {
			c.captureQresyncVanished(uids, earlier)
			hint()
		}
	}
	imapOpts := &imapclient.Options{UnilateralDataHandler: handler}
	rawConn, err := (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, isRetryableTransportError(err), fmt.Errorf("dial IMAP %s: %w", addr, err)
	}

	if c.config.STARTTLS {
		probe := &transportProbe{Conn: rawConn, received: &c.received}
		startTLSOpts := *imapOpts
		startTLSOpts.TLSConfig = c.newTLSConfig(false)
		var conn *imapclient.Client
		// One limit covers the greeting, the reply to STARTTLS and the handshake.
		err := withinLimit(ctx, 3*connectTimeout, func(ctx context.Context) (err error) {
			conn, err = newStartTLSContext(ctx, probe, &startTLSOpts)
			return err
		})
		if err != nil {
			_ = rawConn.Close()
			return nil, retryableConnect(err, probe), fmt.Errorf("IMAP STARTTLS from %s: %w", addr, err)
		}
		return conn, false, nil
	}

	greetingConn := rawConn
	if c.config.TLS {
		tlsConn, err := c.handshakeTLS(ctx, rawConn)
		if err != nil {
			_ = rawConn.Close()
			return nil, retryableConnect(err, nil), fmt.Errorf("TLS handshake with %s: %w", addr, err)
		}
		greetingConn = tlsConn
	}
	probe := &transportProbe{Conn: greetingConn, received: &c.received}
	conn := imapclient.New(probe, imapOpts)
	if err := waitGreetingContext(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, retryableConnect(err, probe), fmt.Errorf("IMAP greeting from %s: %w", addr, err)
	}
	return conn, false, nil
}

// connectTimeout bounds the connection, and then the TLS handshake on it. The
// IMAP client itself bounds the wait for the greeting.
const connectTimeout = 30 * time.Second

// withinLimit runs a step that waits for the server. A step that takes longer
// ends with a timeout of the connection, so it is retried like one, unless the
// caller itself gave up.
func withinLimit(ctx context.Context, limit time.Duration, step func(context.Context) error) error {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := step(limited)
	if err != nil && limited.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("no answer within %s: %w", limit, os.ErrDeadlineExceeded)
	}
	return err
}

func (c *Client) handshakeTLS(ctx context.Context, conn net.Conn) (*tls.Conn, error) {
	tlsConn := tls.Client(conn, c.newTLSConfig(true))
	return tlsConn, withinLimit(ctx, connectTimeout, tlsConn.HandshakeContext)
}

func (c *Client) newTLSConfig(implicit bool) *tls.Config {
	var config *tls.Config
	if c.tlsConfig == nil {
		config = &tls.Config{}
	} else {
		config = c.tlsConfig.Clone()
	}
	if config.ServerName == "" {
		config.ServerName = normalizeHost(c.config.Host)
	}
	if implicit && config.NextProtos == nil {
		config.NextProtos = []string{"imap"}
	}
	return config
}

func waitGreetingContext(ctx context.Context, conn *imapclient.Client) error {
	result := make(chan error, 1)
	go func() { result <- conn.WaitGreeting() }()
	select {
	case err := <-result:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	case <-ctx.Done():
		_ = conn.Close()
		return ctx.Err()
	}
}

func newStartTLSContext(
	ctx context.Context, rawConn net.Conn, options *imapclient.Options,
) (*imapclient.Client, error) {
	result := make(chan struct {
		conn *imapclient.Client
		err  error
	}, 1)
	go func() {
		conn, err := imapclient.NewStartTLS(rawConn, options)
		result <- struct {
			conn *imapclient.Client
			err  error
		}{conn: conn, err: err}
	}()
	select {
	case result := <-result:
		if ctxErr := ctx.Err(); ctxErr != nil {
			if result.conn != nil {
				_ = result.conn.Close()
			}
			return nil, ctxErr
		}
		return result.conn, result.err
	case <-ctx.Done():
		_ = rawConn.Close()
		return nil, ctx.Err()
	}
}

func waitAuthenticationContext(
	ctx context.Context, conn *imapclient.Client, authenticate func() error,
) error {
	return withinLimit(ctx, commandSilence, func(ctx context.Context) error {
		result := make(chan error, 1)
		go func() { result <- authenticate() }()
		select {
		case err := <-result:
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		case <-ctx.Done():
			_ = conn.Close()
			return ctx.Err()
		}
	})
}

// reconnect closes the current connection and re-establishes it.
// Only connection-level state is cleared; per-sync caches
// (messageListCache, msgIDToLabels, seenRFC822IDs, mailbox
// metadata) are preserved so callers can continue operating
// after a transient disconnect.
// Caller must hold mu.
func (c *Client) reconnect(ctx context.Context) error {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.selectedMailbox = ""
	c.selectedUIDValidity = 0
	c.qresyncEnabled = false
	c.clearQresyncCapture()
	c.logger.Debug("reconnecting to IMAP server", "addr", c.config.Addr())
	return c.connect(ctx)
}

// withConn runs fn with the active connection, connecting if necessary.
// It holds the mutex for the duration of fn.
// If fn returns a network error the dead connection is cleared so the next
// call reconnects cleanly.
func (c *Client) withConn(ctx context.Context, fn func(*imapclient.Client) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.connect(ctx); err != nil {
		return err
	}
	err := fn(c.conn)
	if err != nil && isNetworkError(err) {
		c.invalidateConnLocked(c.conn)
	}
	return err
}

// withDraftConn keeps a draft operation's transport tied to its context.
// The callback may wait for a server response, so cancellation closes the
// captured connection and prevents it from being reused.
func (c *Client) withDraftConn(ctx context.Context, fn func(*imapclient.Client) error) error {
	return c.withConn(ctx, func(conn *imapclient.Client) error {
		cancelDone := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			_ = conn.Close()
			close(cancelDone)
		})
		defer func() {
			if !stopCancel() {
				<-cancelDone
				c.invalidateConnLocked(conn)
				return
			}
			if ctx.Err() != nil {
				c.invalidateConnLocked(conn)
			}
		}()
		return fn(conn)
	})
}

func (c *Client) invalidateConnLocked(conn *imapclient.Client) {
	if conn == nil || c.conn != conn {
		return
	}
	_ = conn.Close()
	c.conn = nil
	c.selectedMailbox = ""
	c.selectedUIDValidity = 0
	c.qresyncEnabled = false
	c.clearQresyncCapture()
}

// selectMailbox selects a mailbox if not already selected. Caller must hold mu.
func (c *Client) selectMailbox(ctx context.Context, mailbox string) error {
	if c.selectedMailbox == mailbox {
		return nil
	}
	data, err := c.selectCommand(ctx, mailbox, nil)
	if err != nil {
		return fmt.Errorf("SELECT %q: %w", mailbox, err)
	}
	c.selectedMailbox = mailbox
	c.selectedUIDValidity = data.UIDValidity
	c.selectedNumMessages = data.NumMessages
	return nil
}

// listOptionsLocked requests RFC 6154 special-use attributes only when the
// server advertises support. Sending extended LIST options to legacy servers
// can make otherwise valid mailbox enumeration fail.
func (c *Client) listOptionsLocked() *imap.ListOptions {
	if !c.connCaps().Has(imap.CapSpecialUse) {
		return nil
	}
	return &imap.ListOptions{ReturnSpecialUse: true}
}

var (
	commonJunkMailboxes  = []string{"Spam", "[Gmail]/Spam", "Junk", "Junk Email", "Junk E-mail"}
	commonTrashMailboxes = []string{Trash, "[Gmail]/Trash", "Deleted Items", "Deleted Messages"}
)

// listMailboxesLocked returns all selectable mailboxes, caching the result.
// Also detects special-use attributes (\Trash, \All) for later use.
// Caller must hold mu.
func (c *Client) listMailboxesLocked(ctx context.Context) ([]string, error) {
	if c.mailboxCache != nil {
		return c.mailboxCache, nil
	}

	items, err := c.listCommand(ctx, c.listOptionsLocked())
	if err != nil {
		return nil, fmt.Errorf("LIST: %w", err)
	}

	var names []string
	c.mailboxAttrs = make(map[string][]imap.MailboxAttr, len(items))
	for _, item := range items {
		if hasAttr(item.Attrs, imap.MailboxAttrNoSelect) {
			continue
		}
		names = append(names, item.Mailbox)
		c.mailboxAttrs[item.Mailbox] = item.Attrs
		// Received-mail roles deny outgoing trust regardless of how the
		// mailbox is advertised or configured. RFC 6154 roles describe
		// intended use, not authorship proof, so this records every LIST
		// entry carrying \All, \Junk, or \Trash — independently of any
		// \Sent or \Drafts role — a mailbox advertised with BOTH \Sent
		// and \Drafts (the roles conflict, so the entry is ambiguous), and
		// the INBOX name, where placement carries no outgoing assumption at
		// all. The evidence always comes from the authenticated LIST
		// response, never the mailbox name alone; the trust predicate
		// additionally rejects INBOX before discovery has run.
		if strings.EqualFold(item.Mailbox, "INBOX") ||
			hasAttr(item.Attrs, imap.MailboxAttrAll) ||
			hasAttr(item.Attrs, imap.MailboxAttrJunk) ||
			hasAttr(item.Attrs, imap.MailboxAttrTrash) ||
			(hasAttr(item.Attrs, imap.MailboxAttrSent) &&
				hasAttr(item.Attrs, imap.MailboxAttrDrafts)) {
			if c.conflictingRoleMailboxes == nil {
				c.conflictingRoleMailboxes = map[string]bool{}
			}
			c.conflictingRoleMailboxes[item.Mailbox] = true
		}
		if hasAttr(item.Attrs, imap.MailboxAttrSent) || hasAttr(item.Attrs, imap.MailboxAttrDrafts) {
			// An unambiguous \Sent or \Drafts advertisement is the narrow
			// trust assumption that authorizes refreshing an archived
			// snapshot from that placement.
			if !c.conflictingRoleMailboxes[item.Mailbox] {
				if c.advertisedOutgoingMailboxes == nil {
					c.advertisedOutgoingMailboxes = map[string]bool{}
				}
				c.advertisedOutgoingMailboxes[item.Mailbox] = true
				if hasAttr(item.Attrs, imap.MailboxAttrSent) {
					if c.advertisedSentMailboxes == nil {
						c.advertisedSentMailboxes = map[string]bool{}
					}
					c.advertisedSentMailboxes[item.Mailbox] = true
				}
				if hasAttr(item.Attrs, imap.MailboxAttrDrafts) {
					if c.advertisedDraftsMailboxes == nil {
						c.advertisedDraftsMailboxes = map[string]bool{}
					}
					c.advertisedDraftsMailboxes[item.Mailbox] = true
				}
			}
		}
		if hasAttr(item.Attrs, imap.MailboxAttrTrash) {
			if c.trashMailboxes == nil {
				c.trashMailboxes = make(map[string]bool)
			}
			c.trashMailboxes[item.Mailbox] = true
			if c.trashMailbox == "" {
				c.trashMailbox = item.Mailbox
			}
		}
		if c.allMailFolder == "" && hasAttr(item.Attrs, imap.MailboxAttrAll) {
			c.allMailFolder = item.Mailbox
		}
		if hasAttr(item.Attrs, imap.MailboxAttrJunk) {
			if c.junkMailboxes == nil {
				c.junkMailboxes = make(map[string]bool)
			}
			c.junkMailboxes[item.Mailbox] = true
			if c.junkMailbox == "" {
				c.junkMailbox = item.Mailbox
			}
		}
	}

	// Fallback: look for common junk/spam folder names when no mailbox
	// advertises \Junk, skipping folders with non-discard special-use roles.
	if len(c.junkMailboxes) == 0 {
		for _, candidate := range commonJunkMailboxes {
			for _, mb := range names {
				if strings.EqualFold(mb, candidate) && !hasNonDiscardRole(c.mailboxAttrs[mb]) {
					if c.junkMailboxes == nil {
						c.junkMailboxes = make(map[string]bool)
					}
					c.junkMailboxes[mb] = true
					if c.junkMailbox == "" {
						c.junkMailbox = mb
					}
				}
			}
		}
	}

	// Fallback: look for common trash folder names when no mailbox
	// advertises \Trash, skipping folders with non-discard special-use roles.
	if len(c.trashMailboxes) == 0 {
		for _, candidate := range commonTrashMailboxes {
			for _, mb := range names {
				if strings.EqualFold(mb, candidate) && !hasNonDiscardRole(c.mailboxAttrs[mb]) {
					if c.trashMailboxes == nil {
						c.trashMailboxes = make(map[string]bool)
					}
					c.trashMailboxes[mb] = true
					if c.trashMailbox == "" {
						c.trashMailbox = mb
					}
				}
			}
		}
	}

	c.mailboxCache = names
	return names, nil
}

// clearMailboxDiscoveryLocked discards connection-derived mailbox and
// special-use metadata. Conservative fallback calls this after reconnect so
// the authoritative scan cannot reuse a mailbox topology from the failed
// QRESYNC connection.
func (c *Client) clearMailboxDiscoveryLocked() {
	c.mailboxCache = nil
	c.mailboxAttrs = nil
	c.trashMailbox = ""
	c.trashMailboxes = nil
	c.junkMailbox = ""
	c.junkMailboxes = nil
	c.allMailFolder = ""
	c.advertisedOutgoingMailboxes = nil
	c.advertisedSentMailboxes = nil
	c.advertisedDraftsMailboxes = nil
	c.conflictingRoleMailboxes = nil
}

// enumerateMailboxSearchCriteria always constrains the search with an
// explicit UID range: some servers (e.g. iCloud) return sequence-number-like
// values for an unconstrained UID SEARCH, which later fail to fetch.
// Callers must not run the search against an empty mailbox, where the "*"
// in the range has no referent and some servers answer BAD.
func enumerateMailboxSearchCriteria(since, before time.Time, minUID imap.UID) *imap.SearchCriteria {
	if minUID == 0 {
		minUID = 1
	}
	var allUIDs imap.UIDSet
	allUIDs.AddRange(minUID, 0)

	criteria := &imap.SearchCriteria{
		UID: []imap.UIDSet{allUIDs},
	}
	if !since.IsZero() {
		criteria.Since = since
	}
	if !before.IsZero() {
		criteria.Before = before
	}
	return criteria
}

func messageIDHeaderFetchOptions() *imap.FetchOptions {
	return &imap.FetchOptions{
		UID:   true,
		Flags: true,
		BodySection: []*imap.FetchItemBodySection{{
			Specifier:    imap.PartSpecifierHeader,
			HeaderFields: []string{"Message-ID"},
			Peek:         true,
		}},
	}
}

// fullHeaderFetchOptions requests the whole header block. It is the fallback
// for servers that return an empty HEADER.FIELDS section; see
// fetchMessageIDChunk.
func fullHeaderFetchOptions() *imap.FetchOptions {
	return &imap.FetchOptions{
		UID: true,
		BodySection: []*imap.FetchItemBodySection{{
			Specifier: imap.PartSpecifierHeader,
			Peek:      true,
		}},
	}
}

func addMessageIDsFromHeaderFetchResults(dst map[string]bool, msgs []*imapclient.FetchMessageBuffer) {
	for _, msg := range msgs {
		if len(msg.BodySection) == 0 {
			continue
		}
		if msgID := rawMIMEMessageID(msg.BodySection[0].Bytes); msgID != "" {
			dst[msgID] = true
		}
	}
}

// mailboxScan is the resolved enumeration plan for one mailbox on a listing
// without QRESYNC. It is computed once, before the label map is built, so the
// label map and the message listing cannot disagree about what changed: a
// mailbox skipped by one and enumerated by the other would publish a Reset
// delta with no membership observations behind it.
type mailboxScan struct {
	skip     bool       // membership provably unchanged; publish a no-op delta
	reset    bool       // republish the whole mailbox
	uids     []imap.UID // UIDs to fetch and list
	vanished []imap.UID // UIDs that left the mailbox since the baseline
	known    []uint32   // resulting KnownUIDs baseline
	err      error      // enumeration failed; the run is not authoritative
}

// statusMessageCount reports whether the server's MESSAGES count is known and
// equals want.
func statusMessageCount(state FolderState, want int) bool {
	return state.NumMessages != nil && int(*state.NumMessages) == want
}

// planMailboxScans decides, per mailbox, whether a listing can skip the mailbox
// entirely, enumerate only UIDs at or above the saved UIDNEXT, or must
// enumerate it in full.
//
// STATUS MESSAGES stands in for the change tracking CONDSTORE would provide.
// UIDNEXT is monotonic within a UIDVALIDITY epoch and is raised by every
// APPEND, so an unchanged UIDNEXT proves no message arrived; an unchanged
// message count then proves none was expunged either. When UIDNEXT has
// advanced, the same count check applied to the merged UID set proves that
// nothing below the high water mark vanished while the new messages arrived.
//
// Every uncertainty resolves toward more enumeration, never less: membership
// rows are only ever written from UIDs the client actually observed, so a
// baseline can lag the server but cannot spuriously exceed it, and a lagging
// baseline fails the count check and triggers a full rebuild.
//
// Caller must hold c.mu.
func (c *Client) planMailboxScans(
	ctx context.Context, mailboxes []string, statuses map[string]FolderState,
) map[string]mailboxScan {
	scans := make(map[string]mailboxScan, len(mailboxes))
	for _, mailbox := range mailboxes {
		scans[mailbox] = c.planMailboxScan(ctx, mailbox, statuses)
	}
	return scans
}

func (c *Client) planMailboxScan(
	ctx context.Context, mailbox string, statuses map[string]FolderState,
) mailboxScan {
	full := func() mailboxScan {
		uids, err := c.enumerateMailbox(ctx, mailbox, 0)
		if err != nil {
			return mailboxScan{err: err}
		}
		return mailboxScan{reset: true, uids: uids, known: uidsToUint32(uids)}
	}

	status, ok := statuses[mailbox]
	if !ok || c.forceFullEnumeration {
		return full()
	}
	// A nil KnownUIDs means no baseline was ever recorded, which is not the
	// same as a baseline of zero messages: GetIMAPKnownUIDs returns an empty
	// non-nil slice for a mailbox that is genuinely empty.
	prior, ok := c.priorFolderStates[mailbox]
	if !ok || prior.KnownUIDs == nil ||
		prior.UIDValidity != status.UIDValidity ||
		prior.UIDNext > status.UIDNext {
		return full()
	}

	if folderStateUnchanged(prior, status) &&
		statusMessageCount(status, len(prior.KnownUIDs)) {
		return mailboxScan{skip: true, known: cloneKnownUIDs(prior.KnownUIDs)}
	}

	// A server that reports mod-sequences can change flags on an existing
	// message without moving UIDNEXT or the message count, and those messages
	// sit below the high water mark where the search below cannot see them.
	// Only servers that report no mod-sequence at all can be summarised by
	// UIDNEXT plus a count; a QRESYNC server never reaches here, because
	// CHANGEDSINCE handles it.
	if status.HighestModSeq != prior.HighestModSeq {
		return full()
	}

	uids, err := c.enumerateMailbox(ctx, mailbox, imap.UID(prior.UIDNext))
	if err != nil {
		return mailboxScan{err: err}
	}
	// Count the union rather than the sum: "UID SEARCH UID n:*" always returns
	// the last message in the mailbox even when n is past it (RFC 3501 6.4.8),
	// so a search above the high water mark can re-report a UID already in the
	// baseline.
	known := mergeKnownUIDs(prior.KnownUIDs, uids)
	if statusMessageCount(status, len(known)) {
		return mailboxScan{uids: uids, known: known}
	}
	// The counts disagree: something at or below the high water mark vanished.
	// Only a full enumeration can say what, but its answer is a diff, not a
	// reason to republish: prior.KnownUIDs is read back from the stored
	// memberships, so the difference between it and the current UID set names
	// the additions and the removals outright. Republishing instead would cost
	// a Message-ID fetch for every message in the mailbox, twice -- once to
	// rebuild the label map and once to refresh labels downstream.
	current, err := c.enumerateMailbox(ctx, mailbox, 0)
	if err != nil {
		return mailboxScan{err: err}
	}
	added, vanished := diffKnownUIDs(prior.KnownUIDs, current)
	return mailboxScan{
		uids:     added,
		vanished: vanished,
		known:    uidsToUint32(current),
	}
}

// enumerateMailbox lists UIDs in a single mailbox. A non-zero minUID
// restricts the search to UIDs at or above it (new messages since a
// saved UIDNEXT high water mark). It handles network errors with one
// reconnect attempt.
func (c *Client) enumerateMailbox(
	ctx context.Context, mailbox string, minUID imap.UID,
) ([]imap.UID, error) {
	if err := c.selectMailbox(ctx, mailbox); err != nil {
		if isNetworkError(err) {
			c.logger.Warn("network error selecting mailbox, reconnecting",
				"mailbox", mailbox, "error", err)
			if reconErr := c.reconnect(ctx); reconErr != nil {
				return nil, fmt.Errorf(
					"reconnect failed listing mailbox %q: %w",
					mailbox, reconErr)
			}
			if err := c.selectMailbox(ctx, mailbox); err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}

	// An empty mailbox has no UIDs to enumerate. Skipping the search also
	// avoids sending "UID SEARCH UID 1:*", which some servers reject when
	// the mailbox is empty ("*" has no referent).
	if c.selectedNumMessages == 0 {
		return nil, nil
	}

	criteria := enumerateMailboxSearchCriteria(c.since, c.before, minUID)
	searchData, err := c.searchCommand(ctx, criteria)
	if err != nil {
		if isNetworkError(err) {
			c.logger.Warn("network error during UID SEARCH, reconnecting",
				"mailbox", mailbox, "error", err)
			if reconErr := c.reconnect(ctx); reconErr != nil {
				return nil, fmt.Errorf(
					"reconnect failed searching mailbox %q: %w",
					mailbox, reconErr)
			}
			if selErr := c.selectMailbox(ctx, mailbox); selErr != nil {
				return nil, selErr
			}
			searchData, err = c.searchCommand(ctx, criteria)
			if err != nil {
				return nil, fmt.Errorf("UID SEARCH after reconnect in mailbox %q: %w", mailbox, err)
			}
		} else {
			return nil, fmt.Errorf("UID SEARCH in mailbox %q: %w", mailbox, err)
		}
	}

	uidSet, ok := searchData.All.(imap.UIDSet)
	if !ok {
		return nil, nil
	}
	uids, err := expandUIDs(uidSet, maxMailboxUIDs)
	if err != nil {
		return nil, fmt.Errorf("UID SEARCH in mailbox %q: %w", mailbox, err)
	}
	return uids, nil
}

// fetchMailboxMessageIDs counts each Message-ID in the mailbox and returns
// the UIDs whose header was empty and those the server never returned.
// Caller must hold mu.
//
// The last of those three is not the same as the second. A UID with an empty
// header is a live message this run could not identify. A UID left out of the
// response is a message the run learned nothing about, and reading that
// silence as absence removes the message from the published topology.
func (c *Client) fetchMailboxMessageIDs(
	ctx context.Context, mailbox string, uids []imap.UID,
) (map[string]int, []imap.UID, []imap.UID, error) {
	if len(uids) == 0 {
		return nil, nil, nil, nil
	}

	if err := c.selectMailbox(ctx, mailbox); err != nil {
		if !isNetworkError(err) {
			return nil, nil, nil, err
		}
		c.logger.Warn("network error selecting mailbox for label map, reconnecting",
			"mailbox", mailbox, "error", err)
		if reconErr := c.reconnect(ctx); reconErr != nil {
			return nil, nil, nil, fmt.Errorf(
				"reconnect failed building label map for %q: %w",
				mailbox, reconErr)
		}
		if err := c.selectMailbox(ctx, mailbox); err != nil {
			return nil, nil, nil, err
		}
	}

	result := make(map[string]int, len(uids))
	var unidentified []imap.UID
	var missing []imap.UID

	items := make([]batchFetchItem, len(uids))
	for i, uid := range uids {
		items[i].uid = uid
	}
	fetch := func(set imap.UIDSet) ([]*imapclient.FetchMessageBuffer, bool, error) {
		msgs, fatal, err := c.fetchMessageIDChunk(ctx, mailbox, set)
		if err != nil && (fatal || !fetchRefused(err) && !isNetworkError(err)) {
			return nil, true, fmt.Errorf("message-ID fetch failed in %q: %w", mailbox, err)
		}
		return msgs, fatal, err
	}
	markMissing := func(chunk []batchFetchItem, _ error) {
		for _, item := range chunk {
			missing = append(missing, item.uid)
		}
	}
	record := func(chunk []batchFetchItem, msgs []*imapclient.FetchMessageBuffer) []batchFetchItem {
		seen := c.recordMessageIDResults(mailbox, result, &unidentified, msgs)
		var omitted []batchFetchItem
		for _, item := range chunk {
			if !seen[item.uid] {
				omitted = append(omitted, item)
			}
		}
		return omitted
	}
	err := fetchMailboxItems(ctx, items, fetch, markMissing, record, func(withheld []batchFetchItem) {
		var absent []imap.UID
		for _, item := range withheld {
			absent = append(absent, item.uid)
		}
		present, err := c.confirmOmittedPresent(ctx, mailbox, absent)
		for _, uid := range absent {
			if err != nil || present[uid] {
				missing = append(missing, uid)
			}
		}
	})
	if err != nil {
		return result, unidentified, missing, err
	}
	if len(missing) > 0 {
		c.logger.Warn("label map is missing UIDs the server did not return",
			"mailbox", mailbox, "uids", len(missing))
	}
	return result, unidentified, missing, nil
}

// recordMessageIDResults records a membership for every message the server
// returned and reports which UIDs those were.
func (c *Client) recordMessageIDResults(
	mailbox string,
	result map[string]int,
	unidentified *[]imap.UID,
	msgs []*imapclient.FetchMessageBuffer,
) map[imap.UID]bool {
	seen := make(map[imap.UID]bool, len(msgs))
	for _, msg := range msgs {
		seen[msg.UID] = true
		var rfc822MessageID string
		if len(msg.BodySection) > 0 {
			rfc822MessageID = rawMIMEMessageID(msg.BodySection[0].Bytes)
		}
		c.recordMembershipLocked(
			mailbox, msg.UID, "", rfc822MessageID, [32]byte{}, 0, msg.Flags)
		if rfc822MessageID == "" {
			*unidentified = append(*unidentified, msg.UID)
		} else {
			result[rfc822MessageID]++
		}
	}
	return seen
}

// buildLabelMap enumerates every mailbox except \All (whose memberships come
// from the other mailboxes) and fetches Message-ID headers to build a
// Message-ID → mailbox membership map. When \All is absent, every mailbox is
// included.
//
// A non-nil scans supplies the enumeration plan resolved by planMailboxScans;
// mailboxes it marks unchanged contribute no entries because their membership
// rows already carry the answer, and mailboxes it marks incremental contribute
// only their new UIDs. Skipping this way is a success, not a degradation: the
// returned completeness flag stays true, because it reports whether the
// published topology is authoritative, not how much of it was re-read.
// Caller must hold mu.
func (c *Client) buildLabelMap(
	ctx context.Context, allMailboxes []string, scans map[string]mailboxScan,
) (bool, []gmailapi.MessageID, error) {
	c.msgIDToLabels = make(map[string][]string)
	complete := true
	var unidentified []gmailapi.MessageID

	for _, mailbox := range allMailboxes {
		if ctx.Err() != nil {
			return false, unidentified, ctx.Err()
		}
		if mailbox == c.allMailFolder {
			continue
		}

		var uids []imap.UID
		var err error
		if scans == nil {
			uids, err = c.enumerateMailbox(ctx, mailbox, 0)
		} else {
			scan := scans[mailbox]
			if scan.skip {
				continue
			}
			uids, err = scan.uids, scan.err
		}
		if err != nil {
			complete = false
			c.logger.Warn("skipping mailbox for label map",
				"mailbox", mailbox, "error", err)
			continue
		}
		if len(uids) == 0 {
			continue
		}

		msgIDs, unidentifiedUIDs, missingUIDs, err := c.fetchMailboxMessageIDs(ctx, mailbox, uids)
		if err != nil {
			complete = false
			c.logger.Warn("failed to fetch envelopes for label map",
				"mailbox", mailbox, "error", err)
			continue
		}
		if len(missingUIDs) > 0 {
			// The map does not describe every message in this mailbox, so the
			// topology built from it is not authoritative. Saying so is what
			// stops a republish deleting the rows of the messages that are
			// absent from it, which for a label-only mailbox is the only
			// record of their membership.
			complete = false
		}
		for _, uid := range unidentifiedUIDs {
			unidentified = append(unidentified, gmailapi.MessageID{
				ID: compositeID(mailbox, uid),
			})
		}

		for msgID, count := range msgIDs {
			if count > 1 {
				c.recordRepeatedIDLocked(mailbox, msgID)
			}
			c.msgIDToLabels[msgID] = append(
				c.msgIDToLabels[msgID], mailbox)
		}
		c.logger.Debug("built label map for mailbox",
			"mailbox", mailbox, "messages", len(msgIDs))
	}
	return complete, unidentified, nil
}

// buildMessageListCache enumerates mailboxes and populates
// c.messageListCache. On Gmail (detected via [Gmail]/ prefix),
// only \All + Trash + Junk are enumerated since Gmail's All Mail
// is a superset minus Trash/Spam. On non-Gmail servers with \All,
// all selectable mailboxes are enumerated with RFC822 Message-ID
// dedup to handle overlaps. A label map is built from non-\All
// mailboxes so labels are preserved.
// Caller must hold mu and have an active connection.
func (c *Client) buildMessageListCache(ctx context.Context) error {
	// Stay conservative until both membership collection and message
	// enumeration finish. Any recoverable mailbox failure makes labels from
	// this listing additive rather than authoritative.
	c.labelMapComplete = false
	c.seenRFC822IDs = nil
	c.repeatedIDs = nil
	c.seenTrustedRFC822IDs = nil
	c.relocationTargets = nil
	c.preferredRawSourceIDs = nil
	c.activeSourceAliases = nil
	c.observedMailboxDeltas = nil
	c.observedMemberships = nil
	c.copyOf = nil
	c.archivedCopies = nil

	var allMailboxes, listMailboxes []string
	var isGmailAllMail bool
	buildMailboxPlan := func(mailboxes []string) error {
		for _, folder := range c.folderFilterInclude {
			if len(filterMailboxes(mailboxes, []string{folder}, nil)) == 0 {
				return unknownFolderError(folder, mailboxes)
			}
		}
		for _, folder := range c.folderFilterExclude {
			if len(filterMailboxes(mailboxes, []string{folder}, nil)) == 0 {
				c.logger.Warn("IMAP folder exclusion matches no selectable mailbox", "mailbox", folder)
			}
		}

		allMailboxes = filterMailboxes(
			mailboxes,
			c.effectiveFolderIncludeLocked(),
			c.folderFilterExclude,
		)
		listMailboxes = allMailboxes
		isGmailAllMail = false
		if c.allMailFolder != "" {
			isGmailAllMail = strings.HasPrefix(c.allMailFolder, "[Gmail]/")
			if isGmailAllMail && slices.Contains(allMailboxes, c.allMailFolder) {
				// Gmail's All Mail contains every message except Trash
				// and Spam. Enumerate those alongside All Mail to catch
				// messages only in those folders, but only when each
				// mailbox remains in the effective folder filter.
				listMailboxes = []string{c.allMailFolder}
				for _, mailbox := range allMailboxes {
					if mailbox != c.allMailFolder && (c.trashMailboxes[mailbox] || c.junkMailboxes[mailbox]) {
						listMailboxes = append(listMailboxes, mailbox)
					}
				}
			}
		}
		c.preferredRawSourceIDs = nil
		if c.allMailFolder != "" {
			c.preferredRawSourceIDs = make(map[[32]byte]string)
		}
		return nil
	}

	mailboxes, err := c.listMailboxesLocked(ctx)
	if isNetworkError(err) {
		if reconErr := c.reconnect(ctx); reconErr != nil {
			return fmt.Errorf("reconnect after LIST error: %w", reconErr)
		}
		c.clearMailboxDiscoveryLocked()
		mailboxes, err = c.listMailboxesLocked(ctx)
	}
	if err != nil {
		return err
	}
	if err := buildMailboxPlan(mailboxes); err != nil {
		return err
	}
	// Folder-state tracking skips unchanged mailboxes via STATUS
	// UIDVALIDITY/UIDNEXT. Disabled under a date filter because a
	// filtered run does not fetch everything up to UIDNEXT, so the
	// high water mark would be wrong. When an \All mailbox exists, the label
	// map still needs full enumeration if anything changed, but a fully
	// unchanged resync can return immediately.
	trackFolders := c.since.IsZero() && c.before.IsZero()
	var folderStatuses map[string]FolderState
	if trackFolders {
		c.observedFolderStates = make(map[string]FolderState, len(allMailboxes))
		folderStatuses = c.observeFolderStates(ctx, allMailboxes)
	} else {
		c.clearFolderAcknowledgements()
	}

	qresyncFallback := false
	if trackFolders {
		requireQresync := !c.forceFullEnumeration &&
			!c.labelsSnapshotFilteredLocked() &&
			len(c.priorFolderStates) > 0
		qresyncMessages, handled, deltaErr := c.tryBuildQresyncMessageList(ctx, allMailboxes, folderStatuses)
		switch {
		case deltaErr != nil:
			// A failed attempt has already issued ENABLE and CONDSTORE SELECTs
			// and left partial deltas behind, so the connection and every
			// observation derived from it are discarded before enumerating.
			c.logger.Warn("QRESYNC failed, reconnecting for full enumeration", "error", deltaErr)
			c.observedMailboxDeltas = nil
			c.observedFolderStates = make(map[string]FolderState, len(allMailboxes))
			c.messageListCache = nil
			c.clearFolderAcknowledgements()
			if reconErr := c.reconnect(ctx); reconErr != nil {
				return fmt.Errorf("reconnect after QRESYNC failure: %w", reconErr)
			}
			c.clearMailboxDiscoveryLocked()
			mailboxes, listErr := c.listMailboxesLocked(ctx)
			if listErr != nil {
				return fmt.Errorf("LIST after QRESYNC fallback: %w", listErr)
			}
			if err := buildMailboxPlan(mailboxes); err != nil {
				return err
			}
			c.observedFolderStates = make(map[string]FolderState, len(allMailboxes))
			folderStatuses = c.observeFolderStates(ctx, allMailboxes)
			qresyncFallback = true
		case requireQresync && !handled:
			// Ineligible rather than failed. tryBuildQresyncMessageList returns
			// before issuing a command when no mailbox carries a mod-sequence
			// baseline, so the connection, the mailbox plan and the STATUS
			// results all still stand. A server that never reports a
			// mod-sequence takes this path on every run, where reconnecting
			// would redial and re-STATUS every mailbox to discard nothing.
			c.logger.Info("QRESYNC unavailable, enumerating fully")
			qresyncFallback = true
		case handled:
			return c.finalizeMessageListLocked(ctx, allMailboxes, qresyncMessages)
		}
	}
	scopedSnapshot := c.scannedMailboxSnapshotLocked()
	authoritativeSnapshot := trackFolders && (!c.labelsSnapshotFilteredLocked() || scopedSnapshot)
	if authoritativeSnapshot {
		// Publish every selected mailbox, including a non-nil empty set.
		// Scoped applies preserve every mailbox outside this set.
		c.observedMailboxDeltas = make([]MailboxDelta, 0, len(allMailboxes))
	}

	// A scan without saved folder states or after a QRESYNC fallback builds an
	// authoritative membership map even when the server has no \All mailbox.
	// It is the mailbox coverage that makes the map authoritative, not a full
	// re-read: a mailbox the scan plan proves unchanged contributes a no-op
	// delta carrying its stored baseline, so the published topology still spans
	// every mailbox and the store reconciles that mailbox's labels from the
	// membership rows the no-op preserves. Filtered saved-state scans remain
	// additive.
	fullScanWithoutAll := c.allMailFolder == "" &&
		trackFolders &&
		(c.forceFullEnumeration || qresyncFallback || len(c.priorFolderStates) == 0) &&
		c.config != nil &&
		len(c.config.Folders) == 0 &&
		len(c.folderFilterInclude) == 0 &&
		len(c.folderFilterExclude) == 0
	buildMembershipMap := c.allMailFolder != "" || fullScanWithoutAll || scopedSnapshot

	// Resolve every mailbox's enumeration plan up front so the label map and
	// the listing below agree. Only the no-\All path takes shortcuts; with an
	// \All mailbox both consumers keep their previous behaviour.
	var scans map[string]mailboxScan
	if trackFolders && c.allMailFolder == "" {
		scans = c.planMailboxScans(ctx, allMailboxes, folderStatuses)
	}
	labelMapComplete := false
	var unidentifiedMembershipMessages []gmailapi.MessageID
	if c.allMailFolder != "" {
		// On non-Gmail servers with \All, enumerate all selectable
		// mailboxes — \All may not be a superset of every folder.
		c.logger.Info("detected All Mail folder via \\All attribute",
			"folder", c.allMailFolder,
			"gmail", isGmailAllMail,
			"trash", c.trashMailbox,
			"junk", c.junkMailbox,
			"total_mailboxes", len(allMailboxes))
	}
	if buildMembershipMap {
		var mapErr error
		labelMapComplete, unidentifiedMembershipMessages, mapErr = c.buildLabelMap(ctx, allMailboxes, scans)
		if mapErr != nil {
			return mapErr
		}
		if labelMapComplete {
			// A complete membership map lets the first raw result carry every
			// mailbox label before overlapping copies become dedup stubs.
			c.seenRFC822IDs = make(map[string]firstCopy)
			c.seenTrustedRFC822IDs = make(map[string]bool)
		}
	}

	var messages []gmailapi.MessageID
	activeSourceAliases := make(map[string]string)
	var unchangedFolders int

	listOne := func(mailbox string) bool {
		var observed *FolderState
		var trackState FolderState
		var canTrackFolder bool
		var scan mailboxScan
		planned := false
		if trackFolders && c.allMailFolder == "" {
			if status, ok := folderStatuses[mailbox]; ok {
				observed = &status
				trackState = status
				canTrackFolder = true
				if scans != nil {
					scan, planned = scans[mailbox], true
					if scan.err != nil {
						c.logger.Warn("skipping mailbox",
							"mailbox", mailbox, "error", scan.err)
						return false
					}
					if scan.skip {
						// Publish an explicit no-op delta rather than dropping
						// the mailbox. ApplyIMAPMailboxDeltas derives the
						// current topology from the delta list alone and
						// retires -- and tombstones the messages of -- every
						// mailbox missing from it.
						trackState.KnownUIDs = scan.known
						c.observedFolderStates[mailbox] = trackState
						c.observedMailboxDeltas = append(c.observedMailboxDeltas, MailboxDelta{
							Mailbox:     mailbox,
							State:       trackState,
							Incremental: true,
						})
						unchangedFolders++
						// Flag changes move neither UIDNEXT nor the message
						// count, so "unchanged" here says nothing about flags.
						c.refreshKnownFlagsLocked(ctx, mailbox, status, scan)
						return true
					}
				}
			}
		} else if trackFolders && c.allMailFolder != "" {
			if status, ok := folderStatuses[mailbox]; ok {
				trackState = status
				canTrackFolder = true
			}
		}

		var uids []imap.UID
		var knownUIDs []uint32
		if planned {
			uids, knownUIDs = scan.uids, scan.known
		} else {
			var err error
			uids, err = c.enumerateMailbox(ctx, mailbox, 0)
			if err != nil {
				c.logger.Warn("skipping mailbox", "mailbox", mailbox, "error", err)
				return false
			}
			knownUIDs = uidsToUint32(uids)
		}
		if observed != nil {
			observed.KnownUIDs = knownUIDs
			observed.UIDNext = baselineUIDNext(observed.UIDNext, knownUIDs)
			c.observedFolderStates[mailbox] = *observed
		}
		if canTrackFolder {
			trackState.KnownUIDs = knownUIDs
			trackState.UIDNext = baselineUIDNext(trackState.UIDNext, knownUIDs)
			c.trackFolderMessages(mailbox, trackState, uids)
		}
		if prior, ok := c.priorFolderStates[mailbox]; ok &&
			prior.UIDValidity == trackState.UIDValidity {
			c.loadSourceMessageAliases(mailbox, uids)
		}
		for _, uid := range uids {
			sourceMessageID := compositeID(mailbox, uid)
			messages = append(messages, gmailapi.MessageID{
				ID:       sourceMessageID,
				ThreadID: "",
			})
			if prior, ok := c.priorFolderStates[mailbox]; ok &&
				prior.UIDValidity == trackState.UIDValidity {
				if canonicalSourceMessageID := c.sourceMessageAliases[sourceMessageID]; canonicalSourceMessageID != "" {
					activeSourceAliases[sourceMessageID] = canonicalSourceMessageID
				}
			}
		}
		if canTrackFolder {
			_, hadPrior := c.priorFolderStates[mailbox]
			// A planned scan already decided whether this mailbox needs a full
			// republish; without a plan every listing is a full one.
			reset := !hadPrior || !planned || scan.reset
			if prior, ok := c.priorFolderStates[mailbox]; ok && prior.UIDValidity != trackState.UIDValidity {
				reset = true
			}
			c.observedMailboxDeltas = append(c.observedMailboxDeltas, MailboxDelta{
				Mailbox:      mailbox,
				State:        trackState,
				ChangedUIDs:  append([]imap.UID(nil), uids...),
				VanishedUIDs: append([]imap.UID(nil), scan.vanished...),
				Reset:        reset,
			})
			if planned && !reset {
				c.refreshKnownFlagsLocked(ctx, mailbox, trackState, scan)
			}
		}
		c.logger.Debug("listed mailbox", "mailbox", mailbox, "count", len(uids))
		return true
	}

	if c.listProgress != nil {
		c.listProgress(0, len(listMailboxes), "", 0, 0)
	}
	enumerationComplete := true
	for i, mailbox := range listMailboxes {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !listOne(mailbox) {
			enumerationComplete = false
		}
		if c.listProgress != nil {
			c.listProgress(i+1, len(listMailboxes), mailbox, len(messages), unchangedFolders)
		}
	}
	for _, message := range unidentifiedMembershipMessages {
		mailbox, _, parseErr := parseCompositeID(message.ID)
		if parseErr == nil && !slices.Contains(listMailboxes, mailbox) {
			messages = append(messages, message)
		}
	}
	statusesComplete := folderStatusesCoverMailboxes(allMailboxes, folderStatuses)
	if authoritativeSnapshot && (!statusesComplete || !labelMapComplete || !enumerationComplete) {
		labelMapComplete = false
		c.observedFolderStates = nil
		c.observedMailboxDeltas = nil
		c.clearFolderAcknowledgements()
	} else if authoritativeSnapshot && c.allMailFolder != "" {
		if labelMapComplete && enumerationComplete {
			deltaByMailbox := make(map[string]int, len(c.observedMailboxDeltas))
			for i, delta := range c.observedMailboxDeltas {
				deltaByMailbox[delta.Mailbox] = i
			}
			for _, mailbox := range allMailboxes {
				state := folderStatuses[mailbox]
				deltaIndex, hasDelta := deltaByMailbox[mailbox]
				if hasDelta {
					state.KnownUIDs = append(
						[]uint32(nil), c.observedMailboxDeltas[deltaIndex].State.KnownUIDs...)
				} else {
					state.KnownUIDs = make([]uint32, 0)
					for _, observation := range c.observedMemberships {
						if observation.Mailbox == mailbox && observation.UIDValidity == state.UIDValidity {
							state.KnownUIDs = append(state.KnownUIDs, observation.UID)
						}
					}
					slices.Sort(state.KnownUIDs)
				}
				// The snapshot rebuilds the state from STATUS, whose UIDNEXT was
				// read before the enumeration that produced these UIDs. A message
				// delivered in between belongs to the baseline and sits at or
				// above that mark, so the saved UIDNEXT has to cover it.
				state.UIDNext = baselineUIDNext(state.UIDNext, state.KnownUIDs)
				if hasDelta {
					c.observedMailboxDeltas[deltaIndex].State = state
				} else {
					c.observedMailboxDeltas = append(c.observedMailboxDeltas, MailboxDelta{
						Mailbox: mailbox,
						State:   state,
						Reset:   true,
					})
				}
				c.observedFolderStates[mailbox] = state
			}
		}
	}
	if authoritativeSnapshot && c.observedMailboxDeltas != nil &&
		!deltasCoverMailboxes(allMailboxes, c.observedMailboxDeltas) {
		// Publishing a partial topology is destructive, not merely incomplete:
		// the store retires every mailbox missing from the delta set, deleting
		// its memberships and tombstoning the messages that lived only there.
		c.logger.Warn("incomplete mailbox delta set, suppressing authoritative snapshot",
			"mailboxes", len(allMailboxes), "deltas", len(c.observedMailboxDeltas))
		labelMapComplete = false
		c.observedFolderStates = nil
		c.observedMailboxDeltas = nil
		c.clearFolderAcknowledgements()
	}
	if unchangedFolders > 0 {
		c.logger.Info("skipped unchanged mailboxes",
			"unchanged", unchangedFolders, "total", len(listMailboxes))
	}

	c.activeSourceAliases = activeSourceAliases
	c.labelMapComplete = labelMapComplete && enumerationComplete
	return c.finalizeMessageListLocked(ctx, allMailboxes, messages)
}

// deltasCoverMailboxes reports whether every current mailbox appears in the
// delta set. A mailbox that is genuinely gone is absent from mailboxes too, so
// a shortfall here means the listing dropped one, not that the server did.
func deltasCoverMailboxes(mailboxes []string, deltas []MailboxDelta) bool {
	covered := make(map[string]struct{}, len(deltas))
	for _, delta := range deltas {
		covered[delta.Mailbox] = struct{}{}
	}
	for _, mailbox := range mailboxes {
		if _, ok := covered[mailbox]; !ok {
			return false
		}
	}
	return true
}

func folderStatusesCoverMailboxes(
	mailboxes []string,
	statuses map[string]FolderState,
) bool {
	if len(statuses) != len(mailboxes) {
		return false
	}
	for _, mailbox := range mailboxes {
		if _, ok := statuses[mailbox]; !ok {
			return false
		}
	}
	return true
}

// isNetworkError reports whether err indicates the underlying TCP connection
// was closed or timed out, meaning the IMAP session must be re-established.
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	if response, ok := errors.AsType[*imap.Error](err); ok && response.Type != imap.StatusResponseTypeBye {
		return false // The server answered, whatever its text or the folder name says.
	}
	msg := err.Error()
	return strings.Contains(msg, "use of closed network connection") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "operation timed out") ||
		strings.Contains(msg, "EOF")
}

// mailboxIncludedLocked reports whether mailbox is in the effective folder
// selection. Caller must hold mu.
func (c *Client) mailboxIncludedLocked(mailbox string) bool {
	return len(filterMailboxes(
		[]string{mailbox},
		c.effectiveFolderIncludeLocked(),
		c.folderFilterExclude,
	)) == 1
}

// effectiveFolderIncludeLocked returns the active folder allow list. Caller
// must hold mu.
func (c *Client) effectiveFolderIncludeLocked() []string {
	// CLI --folder replaces config folders when set; otherwise use
	// config.Folders.
	if len(c.folderFilterInclude) > 0 {
		return c.folderFilterInclude
	}
	return c.config.Folders
}

func unknownFolderError(folder string, mailboxes []string) error {
	want := strings.ToLower(folder)
	allowTypo := utf8.RuneCountInString(want) > 1
	var suggestions []string
	for _, mailbox := range mailboxes {
		name := strings.ToLower(mailbox)
		leaf := name[strings.LastIndexAny(name, "./")+1:]
		if strings.Contains(name, want) || allowTypo && (namematch.AtMostOne(name, want) || namematch.AtMostOne(leaf, want)) {
			suggestions = append(suggestions, strconv.Quote(mailbox))
		}
	}
	if len(suggestions) == 0 {
		return fmt.Errorf("unknown IMAP folder %q", folder)
	}
	return fmt.Errorf("unknown IMAP folder %q. Did you mean %s?", folder, strings.Join(suggestions, ", "))
}

// filterMailboxes applies an include list (allow-list) and/or an
// exclude list (deny-list) to the mailbox names returned by LIST.
// Include and exclude are case-insensitive. Empty lists are no-ops.
// If both are non-empty, include is applied first, then exclude.
// When include is empty but exclude is set, the result is all
// mailboxes minus the excluded names (case-insensitive). When
// include is set but exclude is empty, only the names in include
// are kept (case-insensitively).
func filterMailboxes(all []string, include, exclude []string) []string {
	if len(include) == 0 && len(exclude) == 0 {
		return all
	}
	lcInclude := make(map[string]bool, len(include))
	for _, f := range include {
		lcInclude[strings.ToLower(f)] = true
	}
	lcExclude := make(map[string]bool, len(exclude))
	for _, f := range exclude {
		lcExclude[strings.ToLower(f)] = true
	}
	var out = make([]string, 0, len(all))
	for _, m := range all {
		lc := strings.ToLower(m)
		if len(lcInclude) > 0 && !lcInclude[lc] {
			continue
		}
		if len(lcExclude) > 0 && lcExclude[lc] {
			continue
		}
		out = append(out, m)
	}
	return out
}

// hasAttr checks whether attr is in the attrs list.
func hasAttr(attrs []imap.MailboxAttr, attr imap.MailboxAttr) bool {
	return slices.Contains(attrs, attr)
}

// MailboxInfo is the result of listing a mailbox with its count.
type MailboxInfo struct {
	Mailbox     string
	NumMessages int64 // -1 = count unavailable
}

// listMailboxNames returns all selectable mailbox names
// for an already-connected IMAP client. It skips NoSelect mailboxes.
func (c *Client) listMailboxNames(ctx context.Context) ([]string, error) {
	items, err := c.listCommand(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("LIST: %w", err)
	}
	var names []string
	for _, item := range items {
		if hasAttr(item.Attrs, imap.MailboxAttrNoSelect) {
			continue
		}
		names = append(names, item.Mailbox)
	}
	return names, nil
}

// compositeID builds a message identifier as "mailbox|uid".
func compositeID(mailbox string, uid imap.UID) string {
	return mailbox + "|" + strconv.FormatUint(uint64(uid), 10)
}

// parseCompositeID splits a composite message ID into mailbox and UID.
func parseCompositeID(id string) (mailbox string, uid imap.UID, err error) {
	mailbox, rawUID, ok := strings.CutLast(id, "|")
	if !ok {
		return "", 0, fmt.Errorf("invalid IMAP message ID %q (expected mailbox|uid)", id)
	}
	n, parseErr := strconv.ParseUint(rawUID, 10, 32)
	if parseErr != nil {
		return "", 0, fmt.Errorf("invalid UID in message ID %q: %w", id, parseErr)
	}
	return mailbox, imap.UID(n), nil
}

// GetProfile returns the IMAP account profile.
// Uses STATUS INBOX to get the message count; the username is used as the email address.
func (c *Client) GetProfile(ctx context.Context) (*gmailapi.Profile, error) {
	var profile gmailapi.Profile
	err := c.withConn(ctx, func(conn *imapclient.Client) error {
		statusData, err := c.statusCommand(ctx, "INBOX", &imap.StatusOptions{NumMessages: true})
		if err != nil {
			return fmt.Errorf("STATUS INBOX: %w", err)
		}
		var total int64
		if statusData.NumMessages != nil {
			total = int64(*statusData.NumMessages)
		}
		profile = gmailapi.Profile{
			EmailAddress:  c.config.Username,
			MessagesTotal: total,
			HistoryID:     0,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &profile, nil
}

// ListLabels returns all IMAP mailboxes as labels.
func (c *Client) ListLabels(ctx context.Context) ([]*gmailapi.Label, error) {
	var labels []*gmailapi.Label
	err := c.withConn(ctx, func(conn *imapclient.Client) error {
		items, err := c.listCommand(ctx, c.listOptionsLocked())
		if err != nil {
			return fmt.Errorf("LIST: %w", err)
		}
		for _, item := range items {
			labelType := classifyLabelType(item.Mailbox, item.Attrs)
			labels = append(labels, &gmailapi.Label{
				ID:         item.Mailbox,
				Name:       item.Mailbox,
				Type:       labelType,
				SystemRole: systemRoleForMailbox(item.Attrs),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return labels, nil
}

// ListMailboxes returns all selectable mailbox names for this
// account. It connects, authenticates, and runs LIST "" "*. The
// result includes the approximate message count for each folder.
func (c *Client) ListMailboxes(ctx context.Context) ([]MailboxInfo, error) {
	var info []MailboxInfo
	err := c.withConn(ctx, func(conn *imapclient.Client) error {
		names, err := c.listMailboxNames(ctx)
		if err != nil {
			return err
		}
		for _, mb := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			// STATUS round-trip per mailbox — the go-imap/v2 library
			// at v2.0.0-beta.8 does not expose a multi-mailbox batch
			// STATUS call, so we issue one STATUS per folder.  This
			// can be replaced with a single batch STATUS once the
			// library adds a multi-mailbox API or a newer version is
			// adopted. See: github.com/emersion/go-imap/issues
			status, err := c.statusCommand(ctx, mb, &imap.StatusOptions{NumMessages: true})
			if err != nil {
				info = append(info, MailboxInfo{Mailbox: mb, NumMessages: -1})
				continue
			}
			count := int64(0)
			if status.NumMessages != nil {
				count = int64(*status.NumMessages)
			}
			info = append(info, MailboxInfo{Mailbox: mb, NumMessages: count})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return info, nil
}

// ListMessages returns a page of message IDs from all IMAP mailboxes.
//
// The first call (pageToken == "") enumerates all mailboxes and caches the full
// list of message IDs; subsequent calls return successive pages
// using the returned NextPageToken as a numeric offset. This matches the Gmail
// pagination contract so the sync loop checkpoints and reports progress
// frequently on large mailboxes.
func (c *Client) ListMessages(ctx context.Context, query string, pageToken string) (*gmailapi.MessageListResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.connect(ctx); err != nil {
		return nil, err
	}

	// Build the full message ID list once per session.
	if c.messageListCache == nil {
		if err := c.buildMessageListCache(ctx); err != nil {
			return nil, err
		}
	}

	// Parse page offset from token.
	offset := 0
	if pageToken != "" {
		n, err := strconv.Atoi(pageToken)
		if err != nil || n < 0 {
			return &gmailapi.MessageListResponse{}, nil
		}
		offset = n
	}

	all := c.messageListCache
	total := int64(len(all))

	if offset >= len(all) {
		return &gmailapi.MessageListResponse{ResultSizeEstimate: total}, nil
	}

	pageSize := c.listPageSize
	if pageSize == 0 {
		pageSize = listPageSize
	}
	end := offset + min(pageSize, len(all)-offset)

	nextToken := ""
	if end < len(all) {
		nextToken = strconv.Itoa(end)
	}

	return &gmailapi.MessageListResponse{
		Messages:           all[offset:end],
		NextPageToken:      nextToken,
		ResultSizeEstimate: total,
	}, nil
}

// GetMessageRaw fetches a single IMAP message by composite ID.
func (c *Client) GetMessageRaw(ctx context.Context, messageID string) (*gmailapi.RawMessage, error) {
	msgs, err := c.GetMessagesRawBatch(ctx, []string{messageID})
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 || msgs[0] == nil {
		return nil, fmt.Errorf("message %s not found", messageID)
	}
	return msgs[0], nil
}

// GetMessagesRawBatch fetches multiple messages and drops per-item diagnostics
// for legacy callers. Results are returned in the same order as messageIDs.
func (c *Client) GetMessagesRawBatch(ctx context.Context, messageIDs []string) ([]*gmailapi.RawMessage, error) {
	results, err := c.GetMessagesRawBatchWithErrors(ctx, messageIDs)
	return rawBatchMessages(results), err
}

// ListHistory is not supported for IMAP servers.
// Callers should run a full sync instead of incremental sync for IMAP sources.
func (c *Client) ListHistory(_ context.Context, _ uint64, _ string) (*gmailapi.HistoryResponse, error) {
	return nil, errors.New("IMAP does not support history-based incremental sync")
}

// ExpectUIDValidity sets the UIDVALIDITY each mailbox had when the IDs passed to
// TrashMessage and DeleteMessage were recorded. Those calls refuse any other mailbox.
func (c *Client) ExpectUIDValidity(mailboxes map[string]uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expectedUIDValidity = maps.Clone(mailboxes)
}

// selectForRemoval selects a mailbox and checks that uid still names the message
// that it named when it was recorded, and that this message is still there.
// Caller must hold mu.
func (c *Client) selectForRemoval(ctx context.Context, mailbox string, uid imap.UID) error {
	want := c.expectedUIDValidity[mailbox]
	if want == 0 {
		return fmt.Errorf("mailbox %q has no recorded UIDVALIDITY; sync the account and stage the message again", mailbox)
	}
	if err := c.selectMailbox(ctx, mailbox); err != nil {
		return err
	}
	if c.selectedUIDValidity != want {
		return fmt.Errorf("the server renumbered mailbox %q after this message was staged; sync the account and stage it again", mailbox)
	}
	// A server may answer OK for a UID that is no longer there, and the message
	// would count as deleted although another client only moved it. An earlier
	// attempt whose answer was lost looks the same, so the error names both.
	present := false
	if c.selectedNumMessages > 0 {
		found, err := c.searchCommand(ctx, &imap.SearchCriteria{UID: []imap.UIDSet{imap.UIDSetNum(uid)}})
		if err != nil {
			return fmt.Errorf("UID SEARCH in mailbox %q: %w", mailbox, err)
		}
		uids, _ := found.All.(imap.UIDSet)
		present = uids.Contains(uid)
	}
	if !present {
		return fmt.Errorf("the message is no longer in mailbox %q: it was moved or already deleted; sync the account to see which", mailbox)
	}
	return nil
}

// TrashMessage moves a message to the server's Trash folder.
func (c *Client) TrashMessage(ctx context.Context, messageID string) error {
	mailbox, uid, err := parseCompositeID(messageID)
	if err != nil {
		return err
	}
	return c.withConn(ctx, func(conn *imapclient.Client) error {
		canMove := conn.Caps().Has(imap.CapMove)
		if !canMove && !conn.Caps().Has(imap.CapUIDPlus) {
			return errors.New("server supports neither MOVE nor UIDPLUS, so msgvault cannot move one message to Trash safely")
		}
		if err := c.selectForRemoval(ctx, mailbox, uid); err != nil {
			return err
		}
		// Populate trashMailbox via LIST if not yet discovered.
		if c.trashMailbox == "" {
			if _, err := c.listMailboxesLocked(ctx); err != nil {
				c.logger.Warn("failed to discover trash mailbox, will use default", "error", err)
			}
		}
		trashMailbox := c.trashMailbox
		if trashMailbox == "" {
			trashMailbox = Trash
		}
		uidSet := imap.UIDSetNum(uid)
		if canMove {
			if _, err := conn.Move(uidSet, trashMailbox).Wait(); err != nil {
				return fmt.Errorf("MOVE to %q: %w", trashMailbox, err)
			}
			return nil
		}
		// The library's own fallback expunges before it knows the copy succeeded.
		if _, err := conn.Copy(uidSet, trashMailbox).Wait(); err != nil {
			return fmt.Errorf("COPY to %q: %w", trashMailbox, err)
		}
		return expungeUID(conn, uidSet)
	})
}

// DeleteMessage permanently deletes a message using UID STORE \Deleted
// + UID EXPUNGE. Requires the UIDPLUS extension (RFC 4315); without it
// plain EXPUNGE would remove every \Deleted message in the mailbox,
// not just the target.
func (c *Client) DeleteMessage(ctx context.Context, messageID string) error {
	mailbox, uid, err := parseCompositeID(messageID)
	if err != nil {
		return err
	}
	return c.withConn(ctx, func(conn *imapclient.Client) error {
		if !conn.Caps().Has(imap.CapUIDPlus) {
			return errors.New("server does not support UIDPLUS; " +
				"permanent delete requires UID EXPUNGE " +
				"(use trash instead)")
		}
		if err := c.selectForRemoval(ctx, mailbox, uid); err != nil {
			return err
		}
		return expungeUID(conn, imap.UIDSetNum(uid))
	})
}

func expungeUID(conn *imapclient.Client, uidSet imap.UIDSet) error {
	if err := conn.Store(uidSet, &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}, nil).Close(); err != nil {
		return fmt.Errorf("UID STORE \\Deleted: %w", err)
	}
	if err := conn.UIDExpunge(uidSet).Close(); err != nil {
		return fmt.Errorf("UID EXPUNGE: %w", err)
	}
	return nil
}

// BatchDeleteMessages always returns an error to signal that IMAP
// does not support atomic batch deletion. The deletion executor
// falls back to per-message DeleteMessage calls, which avoids the
// double-retry problem that would occur if we deleted some messages
// here and then the executor retried the entire batch.
func (c *Client) BatchDeleteMessages(_ context.Context, _ []string) error {
	return errors.New("IMAP does not support batch delete")
}

// Close logs out and disconnects from the IMAP server.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	conn := c.conn
	c.conn = nil
	c.selectedMailbox = ""
	c.selectedUIDValidity = 0
	limit := time.AfterFunc(connectTimeout, func() { _ = conn.Close() })
	defer limit.Stop()
	if err := conn.Logout().Wait(); err != nil {
		return fmt.Errorf("IMAP logout: %w", err)
	}
	return nil
}
