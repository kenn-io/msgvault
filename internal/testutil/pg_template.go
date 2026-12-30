package testutil

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"go.kenn.io/msgvault/internal/store"
)

// A PostgreSQL fixture used to create a schema and replay InitSchema() into it:
// a few hundred round trips, ~1.5s against a local server and much more on a
// contended CI runner, paid by every fixture. The initialized schema is a pure
// function of the test binary, so each binary builds it once into a template
// database and every fixture is then a CREATE DATABASE ... TEMPLATE clone —
// a file-level copy the server makes in tens of milliseconds. Each fixture
// still gets a private, never-used database produced by the same InitSchema()
// path. A background worker drops clones after cleanup.
//
// Ownership of a template is a session-level advisory lock held on a
// connection pinned for the life of the binary. The server releases it the
// moment that session ends — a clean exit, a panic, or a SIGKILL all look the
// same — so the next binary to start can tell a live template from an
// abandoned one without consulting the host: whatever it can lock, nobody
// owns. That is the whole reclamation story; no pid, boot id, or /proc is
// involved, so it holds on every platform and across containers sharing one
// server.
//
// PostgreSQL scopes advisory locks to the database a session is connected to,
// and every binary here locks through its admin handle on its configured
// database. So a lock taken in one configured database says nothing about a
// template built by a run configured against another database on the same
// server. Every template and clone name therefore carries a scope — a hash of
// the configured database's name — and a sweep judges only names in its own
// scope, where the locks it takes and the locks owners hold are the same
// locks.
const (
	// templateDBPrefix marks a template database as owned by this fixture. The
	// full name carries the scope and the owner token whose advisory lock the
	// building binary holds. It deliberately does not overlap the
	// msgvault_test_ prefix of per-schema fixtures, or the configured
	// database's own name.
	templateDBPrefix = "msgvault_tt_"

	// cloneDBPrefix marks a per-test clone. The name carries the template's
	// scope and owner token, so a sweep that reclaims a template reclaims its
	// clones too.
	cloneDBPrefix = "msgvault_tc_"

	// templateTokenBytes is the width of the owner token: eight bytes, so it is
	// also the advisory lock key.
	templateTokenBytes = 8

	// templateScopeBytes is the width of the scope: the leading bytes of a
	// SHA-256 of the configured database's name.
	templateScopeBytes = 4

	// templateDisableEnv set to "0" turns template cloning off and sends every
	// fixture down the per-schema path. An escape hatch for diagnosing whether
	// cloning is implicated in a failure.
	templateDisableEnv = "MSGVAULT_TEST_PG_TEMPLATE"

	// pgInsufficientPrivilege is the SQLSTATE a role without CREATEDB gets
	// from CREATE DATABASE.
	pgInsufficientPrivilege = "42501"
)

// templateNamePattern and cloneNamePattern are the sole gates on what the
// sweep may consider and what dropOwnedDatabase may drop.
var (
	templateNamePattern = regexp.MustCompile("^" + templateDBPrefix + "([0-9a-f]{8})_([0-9a-f]{16})$")
	cloneNamePattern    = regexp.MustCompile("^" + cloneDBPrefix + "([0-9a-f]{8})_([0-9a-f]{16})_([0-9a-f]{16})$")
)

type cloneDrop struct {
	dbURL, name string
}

var (
	defaultCloneDrops = make(chan cloneDrop, 512)
	cloneDrops        = defaultCloneDrops
	cloneDropMu       sync.Mutex
	cloneDropDrained  = make(chan struct{})

	outsideBubbleMu       sync.Mutex
	outsideBubbleRequests = make(chan func())
	outsideBubbleReplies  = make(chan (<-chan any))
)

const maxPendingCloneDrops = 24

func notifyCloneDropped() {
	cloneDropMu.Lock()
	close(cloneDropDrained)
	cloneDropDrained = make(chan struct{})
	cloneDropMu.Unlock()
}

// waitForCloneDropBackpressure paces new database clones when the background
// drop queue has accumulated finished clones, keeping tmpfs usage bounded on
// parallel bursts without blocking test cleanup.
func waitForCloneDropBackpressure(ctx context.Context) {
	for {
		cloneDropMu.Lock()
		if len(defaultCloneDrops) < maxPendingCloneDrops {
			cloneDropMu.Unlock()
			return
		}
		drained := cloneDropDrained
		cloneDropMu.Unlock()
		select {
		case <-drained:
		case <-ctx.Done():
			return
		}
	}
}

func init() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// Start outside any synctest bubble. pgx ties a connection's timers to the
	// bubble that dialed it, so the worker dials its own session rather than
	// reuse the owner or admin pool,
	// either of which a fixture may have dialed inside a bubble.
	go func() {
		sessions := map[string]*sql.DB{}
		for request := range cloneDrops {
			session, ok := sessions[request.dbURL]
			if !ok {
				config, err := pgx.ParseConfig(request.dbURL)
				if err != nil {
					notifyCloneDropped()
					continue
				}
				config.ConnectTimeout = 5 * time.Second
				session = stdlib.OpenDB(*config)
				sessions[request.dbURL] = session
			}
			dropCloneLogged(session, request.name, logger)
			notifyCloneDropped()
		}
	}()

	// Spawn a launcher goroutine outside any synctest bubble so shared
	// PostgreSQL fixture setup (pgAdminDB, template builds, admin DDL, and
	// net's lazy resolverConfig semaphore) never binds process-wide channels
	// or goroutines to a caller's bubble. Per-fixture *store.Store handles
	// still open and close in the caller's bubble so pgx connection timers
	// stay within the bubble that created them.
	go func() {
		for fn := range outsideBubbleRequests {
			done := make(chan any, 1)
			outsideBubbleReplies <- done
			go func() {
				var panicVal any
				defer func() { done <- panicVal }()
				defer func() { panicVal = recover() }()
				fn()
			}()
		}
	}()
}

// runOutsideBubble runs fn in a goroutine outside any testing/synctest bubble
// and waits for it to finish. Only the goroutine launch handoff is serialized;
// fn runs concurrently and callers must not pass a bubble-owned context whose
// Done channel fn might select on.
func runOutsideBubble(fn func()) {
	outsideBubbleMu.Lock()
	outsideBubbleRequests <- fn
	done := <-outsideBubbleReplies
	outsideBubbleMu.Unlock()
	if panicVal := <-done; panicVal != nil {
		panic(panicVal)
	}
}

// dropCloneLogged drops one clone within a minute and warns when it fails, so
// a stalled or misconfigured server is visible while tests continue.
func dropCloneLogged(session *sql.DB, name string, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := dropOwnedDatabaseOn(ctx, session, name); err != nil {
		logger.Warn("drop PostgreSQL test clone", "database", name, "error", err)
	}
}

var (
	adminDBMu   sync.Mutex
	adminDBs    = map[string]*sql.DB{}
	templatesMu sync.Mutex
	templates   = map[string]*pgTemplate{}
)

// pgAdminDB returns the process-wide administrative handle for a database URL,
// opening it on first use. One handle per URL serves every fixture in the
// binary. It is capped small and intentionally never closed: it lives as long
// as the test binary, and the template's ownership lock is pinned on one of
// its connections.
func pgAdminDB(dbURL string) (*sql.DB, error) {
	adminDBMu.Lock()
	defer adminDBMu.Unlock()

	if db, ok := adminDBs[dbURL]; ok {
		return db, nil
	}

	var (
		db  *sql.DB
		err error
	)
	runOutsideBubble(func() {
		db, err = sql.Open("pgx", dbURL)
	})
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	adminDBs[dbURL] = db

	return db, nil
}

// errTemplateUnavailable marks a server where this role may not create
// databases. Fixtures then use the per-schema path for the rest of the binary.
var errTemplateUnavailable = errors.New("PostgreSQL test template unavailable")

// pgTemplate is the per-binary template for one database URL.
type pgTemplate struct {
	dbURL string
	build func(dbURL string) (scope, token string, owner *sql.Conn, err error)

	mu          sync.Mutex
	scope       string    // lock scope of the configured database; set with token
	token       string    // set once the template is built
	unavailable error     // set once the server refused to create a database; fixtures fall back for good
	owner       *sql.Conn // pinned session holding the ownership lock; never closed
}

// templateFor returns the template for a database URL, creating the record on
// first use. Nothing touches the server until a fixture asks for a clone.
func templateFor(dbURL string) *pgTemplate {
	templatesMu.Lock()
	defer templatesMu.Unlock()

	if tmpl, ok := templates[dbURL]; ok {
		return tmpl
	}

	tmpl := &pgTemplate{dbURL: dbURL, build: buildTemplate}
	templates[dbURL] = tmpl

	return tmpl
}

// name returns the template database's name.
func (p *pgTemplate) name() string {
	return templateDBPrefix + p.scope + "_" + p.token
}

// ensure builds the template on first use and reports whether it is usable.
// Only a role without the privilege to create databases is remembered, as
// errTemplateUnavailable, so later fixtures fall straight back to the
// per-schema path. Any other failure, such as a server that is still starting
// up, is returned to this fixture alone and the next fixture builds again:
// remembering it would silently run every later fixture on the per-schema
// path, which replays the whole schema per test.
func (p *pgTemplate) ensure() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.token != "" {
		return nil
	}
	if p.unavailable != nil {
		return p.unavailable
	}

	var (
		scope, token string
		owner        *sql.Conn
		err          error
	)
	runOutsideBubble(func() {
		scope, token, owner, err = p.build(p.dbURL)
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgInsufficientPrivilege {
		p.unavailable = fmt.Errorf("%w: %w", errTemplateUnavailable, err)

		return p.unavailable
	}
	if err != nil {
		return fmt.Errorf("build PostgreSQL test template: %w", err)
	}
	p.scope, p.token, p.owner = scope, token, owner

	return nil
}

// buildTemplate creates and initializes a template database, returning its
// scope, its owner token, and the pinned session that holds the ownership
// lock. The lock is taken before the database exists so no sweep can ever see
// an unlocked template of ours; the last-used-connection ordering at the end
// is what lets the server accept the template as a clone source.
func buildTemplate(dbURL string) (string, string, *sql.Conn, error) {
	admin, err := pgAdminDB(dbURL)
	if err != nil {
		return "", "", nil, err
	}
	ctx := context.Background()

	scope, err := templateScope(ctx, admin)
	if err != nil {
		return "", "", nil, err
	}

	// Best effort: reclaim what earlier binaries left behind.
	_, _ = sweepOrphanTemplates(ctx, admin, scope)

	token, err := newTemplateToken()
	if err != nil {
		return "", "", nil, err
	}

	owner, err := admin.Conn(ctx)
	if err != nil {
		return "", "", nil, fmt.Errorf("pin template owner session: %w", err)
	}
	if _, err := owner.ExecContext(ctx, "SELECT pg_advisory_lock($1)", templateLockKey(token)); err != nil {
		_ = owner.Close()

		return "", "", nil, fmt.Errorf("take template ownership lock: %w", err)
	}
	release := func() {
		_, _ = owner.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", templateLockKey(token))
		_ = owner.Close()
	}

	name := templateDBPrefix + scope + "_" + token
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		release()

		return "", "", nil, fmt.Errorf("create template database: %w", err)
	}
	if err := initTemplate(ctx, admin, dbURL, name); err != nil {
		dropOwnedDatabase(ctx, admin, name)
		release()

		return "", "", nil, err
	}

	return scope, token, owner, nil
}

// templateScope names the lock space this binary's advisory locks live in: a
// hash of the configured database, which is where the admin handle takes
// them. Asked of the server rather than parsed from the URL so it matches
// whatever database the connection actually landed in.
func templateScope(ctx context.Context, admin *sql.DB) (string, error) {
	var database string
	if err := admin.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil {
		return "", fmt.Errorf("configured database name: %w", err)
	}
	sum := sha256.Sum256([]byte(database))

	return hex.EncodeToString(sum[:templateScopeBytes]), nil
}

// initTemplate makes a fresh template database match the configured one: the
// same extensions, then the production schema through InitSchema().
func initTemplate(ctx context.Context, admin *sql.DB, dbURL, name string) error {
	extensions, err := installedExtensions(ctx, admin)
	if err != nil {
		return err
	}

	st, err := store.OpenContext(ctx, withDatabase(dbURL, name))
	if err != nil {
		return fmt.Errorf("open template database: %w", err)
	}
	for _, extension := range extensions {
		statement := "CREATE EXTENSION IF NOT EXISTS " + pgx.Identifier{extension}.Sanitize()
		// Extension names come from pg_extension and are quoted by pgx.Identifier.
		if _, err := st.DB().ExecContext(ctx, statement); err != nil {
			_ = st.Close()

			return fmt.Errorf("install extension %s in template: %w", extension, err)
		}
	}
	if err := st.InitSchemaContext(ctx); err != nil {
		_ = st.Close()

		return fmt.Errorf("init template schema: %w", err)
	}
	if err := st.Close(); err != nil {
		return fmt.Errorf("close template database: %w", err)
	}

	return nil
}

// installedExtensions lists the extensions present in the configured database,
// which is where a test server's operator installs them (pgvector, say).
func installedExtensions(ctx context.Context, admin *sql.DB) ([]string, error) {
	rows, err := admin.QueryContext(ctx, "SELECT extname FROM pg_extension WHERE extname <> 'plpgsql' ORDER BY extname")
	if err != nil {
		return nil, fmt.Errorf("list extensions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}

	return names, rows.Err()
}

// clone creates a fresh database from the template and returns its name.
func (p *pgTemplate) clone(ctx context.Context) (string, error) {
	admin, err := pgAdminDB(p.dbURL)
	if err != nil {
		return "", err
	}
	suffix := make([]byte, templateTokenBytes)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("random clone name: %w", err)
	}

	name := cloneDBPrefix + p.scope + "_" + p.token + "_" + hex.EncodeToString(suffix)
	// FILE_COPY copies the template's files instead of logging every block to the
	// WAL, which about halves the clone time for a template this small.
	//nolint:gosec // both names are prefixes plus hex tokens generated here.
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE "+p.name()+" STRATEGY FILE_COPY"); err != nil {
		return "", fmt.Errorf("clone template database: %w", err)
	}

	return name, nil
}

// newTemplateToken returns a fresh owner token.
func newTemplateToken() (string, error) {
	buf := make([]byte, templateTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("random template token: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

// templateLockKey is the advisory lock key for an owner token: the token's
// eight bytes read as an integer. The key is meaningful only within one
// scope, since the lock lives in the configured database.
func templateLockKey(token string) int64 {
	raw, err := hex.DecodeString(token)
	if err != nil || len(raw) != templateTokenBytes {
		return 0
	}

	return int64(binary.BigEndian.Uint64(raw)) //nolint:gosec // deliberate reinterpretation of eight random bytes
}

// ownedDatabaseParts returns the scope and owner token carried by a template
// or clone name, or false for any other name. Every name this package creates,
// and every name it drops, passes through here.
func ownedDatabaseParts(name string) (scope, token string, ok bool) {
	if match := templateNamePattern.FindStringSubmatch(name); match != nil {
		return match[1], match[2], true
	}
	if match := cloneNamePattern.FindStringSubmatch(name); match != nil {
		return match[1], match[2], true
	}

	return "", "", false
}

// dropOwnedDatabase removes a template or clone this package created, and does
// nothing at all for any other name. The name reaches SQL only after matching
// one of the two patterns, so the configured database or anyone's
// msgvault_test_ schema cannot be named here whatever a caller passes in.
// FORCE terminates a straggling session — a pool that has not finished
// closing — rather than leaking the database over it.
func dropOwnedDatabase(ctx context.Context, admin *sql.DB, name string) {
	_ = dropOwnedDatabaseOn(ctx, admin, name)
}

// execer is the part of *sql.DB and *sql.Conn a drop needs.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// dropOwnedDatabaseOn is dropOwnedDatabase on a caller-chosen connection, for
// the sweep, which must not need a second pooled connection while it holds one.
func dropOwnedDatabaseOn(ctx context.Context, on execer, name string) error {
	if _, _, ok := ownedDatabaseParts(name); !ok {
		return nil
	}

	_, err := on.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")

	return err
}

// sweepOrphanTemplates reclaims templates, and the clones made from them, whose
// owning binary is gone. Ownership is decided by the server: a token whose
// advisory lock this sweep can take has no live owner, because a live owner
// holds that lock on a pinned session until it exits. A token it cannot lock
// belongs to a running binary and is left alone, clones included. Only names
// in the sweep's own scope are judged: an owner in another scope holds its
// lock in another database, where this sweep cannot see it, so a free key
// here would prove nothing. It returns the names it dropped.
func sweepOrphanTemplates(ctx context.Context, admin *sql.DB, scope string) ([]string, error) {
	names, err := listOwnedDatabases(ctx, admin)
	if err != nil {
		return nil, err
	}
	byToken := map[string][]string{}
	for _, name := range names {
		nameScope, token, ok := ownedDatabaseParts(name)
		if !ok || nameScope != scope {
			continue
		}
		byToken[token] = append(byToken[token], name)
	}

	var dropped []string
	for token, names := range byToken {
		conn, err := admin.Conn(ctx)
		if err != nil {
			return dropped, err
		}
		var unowned bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", templateLockKey(token)).Scan(&unowned); err != nil {
			_ = conn.Close()

			return dropped, err
		}
		if unowned {
			for _, name := range names {
				if err := dropOwnedDatabaseOn(ctx, conn, name); err == nil {
					dropped = append(dropped, name)
				}
			}
			// Session locks outlive the statement; release before the
			// connection goes back to the pool.
			_, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", templateLockKey(token))
		}
		_ = conn.Close()
	}

	return dropped, nil
}

// listOwnedDatabases returns the database names carrying either owned prefix.
func listOwnedDatabases(ctx context.Context, admin *sql.DB) ([]string, error) {
	rows, err := admin.QueryContext(ctx,
		`SELECT datname FROM pg_database WHERE datname LIKE $1 OR datname LIKE $2`,
		likePrefix(templateDBPrefix), likePrefix(cloneDBPrefix))
	if err != nil {
		return nil, fmt.Errorf("list owned databases: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}

	return names, rows.Err()
}

// likePrefix escapes a prefix for LIKE so its underscores match literally.
func likePrefix(prefix string) string {
	escaped := make([]byte, 0, len(prefix)+4)
	for i := range len(prefix) {
		if prefix[i] == '_' || prefix[i] == '%' || prefix[i] == '\\' {
			escaped = append(escaped, '\\')
		}
		escaped = append(escaped, prefix[i])
	}

	return string(escaped) + "%"
}

// withDatabase returns dbURL pointed at another database on the same server.
func withDatabase(dbURL, name string) string {
	parsed, err := url.Parse(dbURL)
	if err != nil {
		return dbURL
	}
	parsed.Path = "/" + name

	return parsed.String()
}
