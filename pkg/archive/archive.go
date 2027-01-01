// Package archive provides Go access to msgvault storage, synchronization and reads.
// It does not discover local configuration, credentials, or data directories.
package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.uber.org/fx"
)

// PostgreSQL selects a database and optionally a schema. Empty Schema preserves
// the connection's search path. URL accepts a PostgreSQL URL or libpq keyword
// DSN. It may carry credentials and must not be logged.
//
// Each concurrent source sync or purge holds one connection for its session
// advisory lock and needs another for its work. MaxOpenConnections 0 keeps
// msgvault's default pool of 25 connections. Otherwise set it to at least the
// number of concurrent syncs and purges plus one; Open rejects 1 and negative
// values. Transaction poolers are not supported.
type PostgreSQL struct {
	URL                string
	Schema             string
	MaxOpenConnections int
	Embeddings         *Embeddings
}

func (p PostgreSQL) validatePool() error {
	if p.MaxOpenConnections < 0 || p.MaxOpenConnections == 1 {
		return fmt.Errorf("PostgreSQL MaxOpenConnections %d cannot hold a sync lock and run its work; "+
			"use 0 for the default pool or at least 2", p.MaxOpenConnections)
	}
	return nil
}

func (p PostgreSQL) connectionURL(extensionSchema, currentPath string) (string, error) {
	if strings.TrimSpace(p.URL) == "" {
		return "", errors.New("archive requires an explicit PostgreSQL connection")
	}
	normalized := sqliteutil.NormalizePostgresDSN(p.URL)
	parsed, err := pgx.ParseConfig(normalized)
	if err != nil {
		return "", errors.New("invalid archive PostgreSQL connection")
	}
	if p.Schema == "" && extensionSchema == "" {
		return normalized, nil
	}
	if parsed.RuntimeParams["options"] != "" {
		return "", errors.New("use PostgreSQL connection parameters instead of options when selecting an archive or pgvector schema")
	}
	path := currentPath
	if p.Schema != "" {
		// A later schema must not replace built-in functions, so pg_catalog comes
		// before the extension schema, where other roles may create functions.
		path = pgx.Identifier{p.Schema}.Sanitize() + ",pg_catalog"
	}
	if extensionSchema != "" && extensionSchema != p.Schema {
		if path != "" {
			path += ","
		}
		path += pgx.Identifier{extensionSchema}.Sanitize()
	}
	if !strings.HasPrefix(normalized, "postgres://") && !strings.HasPrefix(normalized, "postgresql://") {
		quoted := strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(path)
		return normalized + " search_path='" + quoted + "'", nil
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return "", errors.New("invalid archive PostgreSQL URL")
	}
	params := u.Query()
	params.Set("search_path", path)
	u.RawQuery = params.Encode()
	return u.String(), nil
}

// Setup creates or upgrades the selected archive schema. Run it separately
// using a schema-owning database role, before starting runtime readers/writers.
// The caller serializes setup with other setup/upgrade processes.
func Setup(ctx context.Context, postgres PostgreSQL) error {
	return setup(ctx, postgres, false)
}

// RebuildEmbeddings builds and activates embeddings for the configured model.
// Run it as the schema owner with Embed stopped on every archive handle. If it
// fails, call it again to resume. Reopen handles with the new settings afterward.
func RebuildEmbeddings(ctx context.Context, postgres PostgreSQL) (retErr error) {
	if postgres.Embeddings == nil || postgres.Embeddings.Client == nil {
		return errors.New("rebuild embeddings requires an embedding client and descriptor")
	}
	if err := postgres.validatePool(); err != nil {
		return err
	}
	if err := setup(ctx, postgres, true); err != nil {
		return err
	}
	a, err := Open(ctx, postgres)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, a.Close()) }()
	return a.embed(ctx, true)
}

func setup(ctx context.Context, postgres PostgreSQL, rebuild bool) error {
	var cfg vector.Config
	if postgres.Embeddings != nil && postgres.Embeddings.Client != nil {
		var err error
		cfg, err = embeddingConfig(postgres.Embeddings)
		if err != nil {
			return fmt.Errorf("embedding descriptor: %w", err)
		}
	}
	dsn, err := postgres.connectionURL("", "")
	if err != nil {
		return err
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open archive setup connection: %w", err)
	}
	defer func() { _ = db.Close() }()
	if postgres.Schema != "" {
		// CREATE SCHEMA checks database CREATE privilege even when the schema
		// exists, so a provisioned schema's owner skips the statement.
		var exists bool
		if err := db.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", postgres.Schema,
		).Scan(&exists); err != nil {
			return fmt.Errorf("check archive schema: %w", err)
		}
		if !exists {
			if _, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{postgres.Schema}.Sanitize()); err != nil {
				return fmt.Errorf("create archive schema: %w", err)
			}
		}
	}
	if postgres.Embeddings != nil && postgres.Embeddings.Client != nil && postgres.Schema == "" {
		var schema string
		if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
			return err
		}
		archiveOnly := postgres
		archiveOnly.Schema = schema
		dsn, err = archiveOnly.connectionURL("", "")
		if err != nil {
			return err
		}
	}
	st, err := store.OpenPostgresContext(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if err := initArchive(ctx, st); err != nil {
		return err
	}
	if postgres.Embeddings != nil && postgres.Embeddings.Client != nil {
		return setupEmbeddings(ctx, st, cfg, rebuild)
	}
	return nil
}

// initArchive upgrades the schema, including the required policy bootstrap,
// then refreshes policy for activity and settings changed since the last setup.
func initArchive(ctx context.Context, st *store.Store) error {
	if err := st.InitSchemaContext(ctx); err != nil {
		return err
	}
	settings, err := st.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return fmt.Errorf("read conversation policy settings: %w", err)
	}
	now := time.Now()
	if _, err := st.ConfigureConversationPolicy(ctx, settings, now); err != nil {
		return fmt.Errorf("initialize conversation policy: %w", err)
	}
	// Activity can age out of its window while nothing runs. Configuration
	// alone keeps such a room full, so expire it as CLI startup does.
	if _, err := st.ExpireConversationPolicy(ctx, now); err != nil {
		return fmt.Errorf("expire conversation policy: %w", err)
	}
	if _, err := st.ReconfigureConversationPolicy(ctx, now); err != nil {
		return fmt.Errorf("reconfigure conversation policy: %w", err)
	}
	return nil
}

// Archive owns its connection pool.
// Stop and drain calls into it before Close.
type Archive struct {
	app        *lifecycle.App
	store      *store.Store
	embeddings *embeddingRuntime
	vectorErr  error
}

// Open connects to a previously set up archive. It runs no DDL and can use a
// runtime role with only USAGE on the schema and DML on its tables/sequences.
func Open(ctx context.Context, postgres PostgreSQL) (*Archive, error) {
	var cfg vector.Config
	if postgres.Embeddings != nil && postgres.Embeddings.Client != nil {
		var err error
		cfg, err = embeddingConfig(postgres.Embeddings)
		if err != nil {
			return nil, fmt.Errorf("embedding descriptor: %w", err)
		}
	}
	if err := postgres.validatePool(); err != nil {
		return nil, err
	}
	dsn, err := postgres.connectionURL("", "")
	if err != nil {
		return nil, err
	}
	if postgres.Embeddings != nil && postgres.Embeddings.Client != nil {
		db, openErr := sql.Open("pgx", dsn)
		if openErr != nil {
			return nil, openErr
		}
		dsn, err = embeddingConnectionURL(ctx, postgres, db)
		_ = db.Close()
		if err != nil {
			return nil, err
		}
	}
	return openArchive(ctx, func() (*store.Store, error) {
		return store.OpenPostgresContext(ctx, dsn)
	}, fx.Supply(postgres, cfg), fx.Provide(newPostgresArchive))
}

func newPostgresArchive(ctx context.Context, st *store.Store, postgres PostgreSQL, cfg vector.Config) (*Archive, error) {
	var current string
	err := st.DB().QueryRowContext(ctx, "SELECT current_schema()").Scan(&current)
	if err == nil && postgres.Schema != "" && current != postgres.Schema {
		err = errors.New("archive schema does not exist; run Setup first")
	}
	if err == nil {
		err = st.ValidateSchemaContext(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("open initialized archive: %w", err)
	}
	if postgres.MaxOpenConnections != 0 {
		st.DB().SetMaxOpenConns(postgres.MaxOpenConnections)
	}
	a := &Archive{store: st}
	if postgres.Embeddings != nil && postgres.Embeddings.Client != nil {
		a.embeddings, a.vectorErr = openEmbeddings(ctx, st, postgres.Embeddings, cfg)
	}
	return a, nil
}

// Register the pool before checking the schema or opening optional indexes.
// A failed constructor and a caller closing a live archive release it alike.
func openArchive(ctx context.Context, open func() (*store.Store, error), opts ...fx.Option) (*Archive, error) {
	var archive *Archive
	app, err := lifecycle.New(ctx, nil,
		fx.Provide(func() context.Context { return ctx }, func(lc fx.Lifecycle) (*store.Store, error) {
			st, err := open()
			if err == nil {
				lc.Append(fx.StopHook(st.Close))
			}
			return st, err
		}),
		fx.Options(opts...),
		fx.Populate(&archive),
	)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	if err := app.Start(ctx); err != nil {
		return nil, fmt.Errorf("start archive: %w", err)
	}
	archive.app = app
	return archive, nil
}

// Close releases the connection pool. Callers stop their sync workers first.
func (a *Archive) Close() error {
	// Close has its own lifetime, independent of the request that opened the pool.
	if err := a.app.Stop(context.Background()); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}
	return nil
}

// Store returns the archive's store. The Archive owns its connection lifetime.
func (a *Archive) Store() *Store { return a.store }

// QueryEngine returns a query engine for the archive's storage backend.
func (a *Archive) QueryEngine() QueryEngine {
	if a.store.IsPostgreSQL() {
		return query.NewPostgreSQLEngine(a.store.DB())
	}
	return query.NewSQLiteEngine(a.store.DB())
}

// SetupSQLite creates or upgrades an explicitly selected SQLite archive.
// The caller serializes setup with other setup/upgrade processes.
func SetupSQLite(ctx context.Context, path string) error {
	if store.IsPostgresURL(path) {
		return errors.New("SetupSQLite requires a SQLite file path; use Setup for PostgreSQL")
	}
	st, err := store.OpenContext(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	return initArchive(ctx, st)
}

// OpenSQLite opens a previously initialized SQLite archive without schema DDL.
// SQLite uses msgvault's normal CGO build and native driver. A missing file
// is an fs.ErrNotExist error; Open never creates the file or its directory.
func OpenSQLite(ctx context.Context, path string) (*Archive, error) {
	if store.IsPostgresURL(path) {
		return nil, errors.New("OpenSQLite requires a SQLite file path; use Open for PostgreSQL")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open SQLite archive: %w", err)
	}
	return openArchive(ctx, func() (*store.Store, error) {
		return store.OpenContext(ctx, path)
	}, fx.Provide(func(st *store.Store) (*Archive, error) {
		if err := st.ValidateSchemaContext(ctx); err != nil {
			return nil, err
		}
		return &Archive{store: st}, nil
	}))
}
